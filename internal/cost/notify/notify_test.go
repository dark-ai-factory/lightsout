// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/cost/costtest"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestReport_IssueShowsEstimateAndActual(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		ctx := t.Context()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 600)
		e.spend(node, "s2", runrecord.OutcomeFailed, 500)
		if err := e.n.Report(ctx, node, MilestoneMerged("c1")); err != nil {
			t.Fatal(err)
		}
		got := e.notices(e.issue)
		if len(got) != 1 {
			t.Fatalf("comments = %d, want 1", len(got))
		}
		for _, want := range []string{"cost report", "| Estimated | 1000 | 100 | 10 |", "| Actual | 1100 | 2 | 0 |", "| Failed attempts | 500 | 1 | 0 |"} {
			if !strings.Contains(got[0].Body, want) {
				t.Errorf("receipt lacks %q:\n%s", want, got[0].Body)
			}
		}
		if err := e.n.Report(ctx, node, MilestoneMerged("c1")); err != nil {
			t.Fatal(err)
		}
		if n := len(e.notices(e.issue)); n != 1 {
			t.Errorf("a repeat posted: comments = %d, want 1", n)
		}
		if err := e.n.Report(ctx, node, MilestoneMerged("c2")); err != nil {
			t.Fatal(err)
		}
		if n := len(e.notices(e.issue)); n != 2 {
			t.Errorf("second milestone: comments = %d, want 2", n)
		}
		if es := e.audits(); len(es) != 2 || es[0].Target != "cost-report" {
			t.Errorf("audit entries = %d, want 2 reports", len(es))
		}
	})
}

func TestReport_WithoutPlanSaysNoEstimate(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	other, err := e.fk.AddIssue(t.Context(), e.repo, e.alice, "No plan yet", "x")
	if err != nil {
		t.Fatal(err)
	}
	e.subjects.subj[other.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "github", ID: e.alice.ID}} // no plan
	e.spend(other.NodeID, "s1", runrecord.OutcomeSucceeded, 42)
	if err := e.n.Report(t.Context(), other.NodeID, MilestoneAccepted(1)); err != nil {
		t.Fatal(err)
	}
	got := e.notices(other)
	if len(got) != 1 || !strings.Contains(got[0].Body, "no estimate") || !strings.Contains(got[0].Body, "| Actual | 42 |") {
		t.Fatalf("receipt = %+v", got)
	}
	if err := e.n.Report(t.Context(), other.NodeID, "bogus"); !errors.Is(err, ErrInvalidMilestone) {
		t.Errorf("bogus milestone: err = %v, want ErrInvalidMilestone", err)
	}
}

func TestReport_TrainMilestoneIsInvalid(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	if err := e.n.Report(t.Context(), node, Milestone("train:t1")); !errors.Is(err, ErrInvalidMilestone) {
		t.Fatalf("err = %v, want ErrInvalidMilestone", err)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
	if _, found := e.row(noticeID(scopeReport, node, "rev1", "train:t1")); found {
		t.Error("a cost-notice row was written")
	}
	if n := len(e.audits()); n != 0 {
		t.Errorf("audit entries = %d, want 0", n)
	}
}

func TestNotify_NonStandingPlanPostsNothing(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	pv := planned("rev1", specplan.Estimate{Tokens: 10})
	pv.Standing = false
	e.plans.set(node, pv)
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	if err := e.n.Notify(t.Context(), node, cost.Charge{}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
	if _, found := e.row(noticeID(scopeFeature, node, "rev1", "")); found {
		t.Error("a cost-notice row was written")
	}
	if n := len(e.audits()); n != 0 {
		t.Errorf("audit entries = %d, want 0", n)
	}
}

func TestReport_NonStandingPlanSaysNoEstimate(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	pv := planned("rev1", specplan.Estimate{Tokens: 10})
	pv.Standing = false
	e.plans.set(node, pv)
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	if err := e.n.Report(t.Context(), node, MilestoneMerged("c1")); err != nil {
		t.Fatal(err)
	}
	got := e.notices(e.issue)
	if len(got) != 1 || !strings.Contains(got[0].Body, "no estimate") {
		t.Fatalf("receipt = %+v", got)
	}
	es := e.audits()
	if len(es) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(es))
	}
	if rev, ok := es[0].Attrs["plan_revision"]; ok {
		t.Errorf("plan_revision = %q, want the attribute absent (attrs omits an empty revision)", rev)
	}
}

func TestNotify_OverEstimateNotifiesIdeatorAndOwner(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 700)
		e.spend(node, "s2", runrecord.OutcomeFailed, 800)
		e.mustNotify(node, "")
		got := e.notices(e.issue)
		if len(got) != 1 {
			t.Fatalf("comments = %d, want 1", len(got))
		}
		body := got[0].Body
		for _, want := range []string{"@alice", "@carol", "@acme/core", "Over: tokens.", "Work continues: budgets are informational (COST-1).", "| Failed attempts | 800 |"} {
			if !strings.Contains(body, want) {
				t.Errorf("notice lacks %q:\n%s", want, body)
			}
		}
		for _, bad := range []string{"@other/core", "@acme/readonly", "example.com"} {
			if strings.Contains(body, bad) {
				t.Errorf("notice mentions %q:\n%s", bad, body)
			}
		}
		es := e.audits()
		if len(es) != 1 {
			t.Fatalf("audit entries = %d, want 1", len(es))
		}
		want := map[string]string{
			"scope": "feature", "plan_revision": "rev1", "est_tokens": "1000", "est_gpu_seconds": "100", "est_ci_minutes": "10",
			"actual_tokens": "1500", "actual_gpu_seconds": "2", "actual_ci_minutes": "0",
			"failed_tokens": "800", "failed_gpu_seconds": "1", "failed_ci_minutes": "0", "over": "tokens", "comment_id": got[0].ID,
		}
		if diff := cmp.Diff(want, es[0].Attrs); diff != "" {
			t.Errorf("audit attrs (-want +got):\n%s", diff)
		}
		if a := es[0]; a.Action != audit.ActionStateTransition || a.Actor.Kind != audit.ActorFactory || a.Actor.ID != "lightsout-cost" ||
			a.TemplateVersion != "test-1" || a.Outcome != "ok" || a.Target != "cost-over-budget" ||
			a.Subject != (audit.Subject{Kind: audit.SubjectIssue, Repo: string(e.repo), ID: node}) {
			t.Errorf("audit entry = %+v", a)
		}
	})
}

func TestNotify_UnderBudgetPostsNothing(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1000) // equal to the estimate is not over
	e.mustNotify(e.issue.NodeID, "")
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
	if n := len(e.audits()); n != 0 {
		t.Errorf("audit entries = %d, want 0", n)
	}
}

func TestNotify_OncePerPlanRevision(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		e.mustNotify(node, "")
		e.mustNotify(node, "")
		if n := len(e.notices(e.issue)); n != 1 {
			t.Fatalf("a repeat posted: comments = %d, want 1", n)
		}
		e.plans.set(node, planned("rev2", specplan.Estimate{Tokens: 1200, GPUSeconds: 100, CIMinutes: 10}))
		e.mustNotify(node, "")
		if n := len(e.notices(e.issue)); n != 2 {
			t.Errorf("replanned revision still over: comments = %d, want 2", n)
		}
		if n := len(e.audits()); n != 2 {
			t.Errorf("audit entries = %d, want 2", n)
		}
	})
}

func TestNotify_TeamMonthlyBudget(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		big := planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}) // the feature never goes over
		e.plans.set(node, big)
		e.spendTeam(node, "n1", 1200) // 15 Nov: over the 1000-token budget
		e.mustNotify(node, costtest.Team)
		e.mustNotify(node, costtest.Team)
		got := e.notices(e.issue)
		if len(got) != 1 || !strings.Contains(got[0].Body, "2026-11") || !strings.Contains(got[0].Body, "| Budget | 1000 | no limit | 10 |") {
			t.Fatalf("November notices = %+v", got)
		}
		e.clock.Set(time.Date(2026, time.December, 2, 9, 0, 0, 0, time.UTC))
		e.mustNotify(node, costtest.Team) // November's usage is not December's
		if n := len(e.notices(e.issue)); n != 1 {
			t.Fatalf("December before any spend: comments = %d, want 1", n)
		}
		e.spendTeam(node, "d1", 1100)
		e.mustNotify(node, costtest.Team)
		got = e.notices(e.issue)
		if len(got) != 2 || !strings.Contains(got[1].Body, "2026-12") {
			t.Fatalf("December notices = %+v", got)
		}
		// An unlisted repo's team has no budget.
		e.spend(node, "u1", runrecord.OutcomeSucceeded, 5000)
		repoTeam := "_repo:" + strings.Repeat("ab", 32)
		e.mustNotify(node, repoTeam)
		if n := len(e.notices(e.issue)); n != 2 {
			t.Errorf("an unlisted team got a notice: comments = %d", n)
		}
		// Before a plan exists a team breach still posts.
		noPlan, err := e.fk.AddIssue(t.Context(), e.repo, e.alice, "No plan", "x")
		if err != nil {
			t.Fatal(err)
		}
		e.subjects.subj[noPlan.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "github", ID: e.alice.ID}}
		e.clock.Set(time.Date(2027, time.January, 5, 9, 0, 0, 0, time.UTC))
		e.spendTeam(noPlan.NodeID, "j1", 1100)
		e.mustNotify(noPlan.NodeID, costtest.Team)
		got = e.notices(noPlan)
		if len(got) != 1 || !strings.Contains(got[0].Body, "2027-01") || !strings.Contains(got[0].Body, "No code owner could be resolved") {
			t.Errorf("notice before a plan = %+v", got)
		}
	})
}

func TestNotify_NeverPausesWork(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		ctx := t.Context()
		rec := &recordingStore{Store: e.fs}
		e.withConfig(func(c *Config) { c.Store = rec })
		node := e.issue.NodeID
		before, _ := e.plans.Plan(ctx, node)
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		e.ff.set(func(f *faultForge) { f.createErr = errInject })
		if err := e.notify(node, ""); !errors.Is(err, errInject) {
			t.Fatalf("Notify with a failing post: err = %v, want the post error", err)
		}
		if tot, err := e.meter.Feature(ctx, node); err != nil || tot.Records != 1 || tot.All.Tokens != 1500 {
			t.Errorf("ledger after a failed post = %+v, %v", tot, err)
		}
		if n := len(e.notices(e.issue)); n != 0 {
			t.Fatalf("comments = %d, want 0", n)
		}
		// The failed post released its lease: the next call posts at once, exactly one notice.
		e.ff.set(func(f *faultForge) { f.createErr = nil })
		e.mustNotify(node, "")
		if n := len(e.notices(e.issue)); n != 1 {
			t.Fatalf("after the failed post: comments = %d, want 1", n)
		}
		// A feature and a team over budget, and a receipt: still only notice rows are written.
		e.spendTeam(node, "n1", 1200)
		e.mustNotify(node, costtest.Team)
		if err := e.n.Report(ctx, node, MilestoneMerged("c1")); err != nil {
			t.Fatal(err)
		}
		if n := len(e.notices(e.issue)); n != 3 {
			t.Errorf("comments = %d, want the feature notice, the team notice and the receipt", n)
		}
		rec.mu.Lock()
		kinds := append([]store.Kind(nil), rec.kinds...)
		rec.mu.Unlock()
		if len(kinds) == 0 {
			t.Error("no row was written at all")
		}
		for _, k := range kinds {
			if k != store.KindCostNotice {
				t.Errorf("a notice wrote a %q row, want only %q", k, store.KindCostNotice)
			}
		}
		after, _ := e.plans.Plan(ctx, node)
		if diff := cmp.Diff(before.State, after.State); diff != "" || before.Standing != after.Standing {
			t.Errorf("the plan view changed: before %+v after %+v", before, after)
		}
		e.spend(node, "s2", runrecord.OutcomeSucceeded, 10) // work and its records go on
		if tot, _ := e.meter.Feature(ctx, node); tot.Records != 3 {
			t.Errorf("records after the notice = %d, want 3", tot.Records)
		}
	})
}

func TestNotify_InProgressIsNotSuccess(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		id := noticeID(scopeFeature, node, "rev1", "")
		e.seed(payload{
			Scope: scopeFeature, Node: node, Repo: string(e.repo), Number: e.issue.Number, PlanRevision: "rev1", State: statePending, Body: markerLine(id) + "\nheld by another\n",
			LeaseUntil: now0.Add(time.Minute), Attrs: map[string]string{"scope": scopeFeature},
		}, id, string(e.repo))
		if err := e.notify(node, ""); !errors.Is(err, ErrInProgress) {
			t.Errorf("Notify: err = %v, want ErrInProgress", err)
		}
		if err := e.n.Report(t.Context(), node, MilestoneMerged("c1")); err != nil {
			t.Errorf("Report on another key: %v", err)
		}
		if n := len(e.notices(e.issue)); n != 1 { // the receipt only
			t.Errorf("comments = %d, want only the receipt", n)
		}
	})
}

func TestNotify_EmptyNodeIsInvalid(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	if err := e.n.Notify(t.Context(), "", cost.Charge{}); !errors.Is(err, runrecord.ErrInvalid) {
		t.Errorf("Notify: err = %v, want ErrInvalid", err)
	}
	if err := e.n.Report(t.Context(), "", MilestoneMerged("c1")); !errors.Is(err, runrecord.ErrInvalid) {
		t.Errorf("Report: err = %v, want ErrInvalid", err)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

func TestNotify_TooLargeOwnersStillNotify(t *testing.T) { // COST-1
	t.Parallel()
	t.Run("too large", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, false)
		e.withConfig(func(c *Config) {
			c.Owners = func(context.Context, *activation.Active) MentionVetter {
				return ownersFake{err: fmt.Errorf("x: %w", forge.ErrTooLarge)}
			}
		})
		e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
		e.mustNotify(e.issue.NodeID, "")
		got := e.notices(e.issue)
		if len(got) != 1 || !strings.Contains(got[0].Body, "@alice") || !strings.Contains(got[0].Body, noOwners) {
			t.Fatalf("notices = %+v, want one with the ideator and the no-owner line", got)
		}
	})
	t.Run("transient error", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, false)
		e.withConfig(func(c *Config) {
			c.Owners = func(context.Context, *activation.Active) MentionVetter { return ownersFake{err: errInject} }
		})
		e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
		if err := e.notify(e.issue.NodeID, ""); !errors.Is(err, errInject) {
			t.Errorf("err = %v, want the lookup error", err)
		}
		if n := len(e.notices(e.issue)); n != 0 {
			t.Errorf("comments = %d, want 0", n)
		}
	})
}

func TestNotify_UnboundIssueIsMovedAndWritesNothing(t *testing.T) { // COST-1, SEC-10
	t.Parallel()
	e := newEnv(t, false)
	e.subjects.repos = map[string]forge.RepoID{e.issue.NodeID: "elsewhere"} // the row is of the issue's former repo
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	if err := e.notify(e.issue.NodeID, ""); !errors.Is(err, ErrMoved) {
		t.Fatalf("Notify: err = %v, want ErrMoved", err)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
	if _, found := e.row(noticeID(scopeFeature, e.issue.NodeID, "rev1", "")); found {
		t.Errorf("a cost-notice row was written")
	}
	// An issue with no intake row at all is moved too.
	e.subjects.mu.Lock()
	delete(e.subjects.subj, e.issue.NodeID)
	e.subjects.mu.Unlock()
	if err := e.notify(e.issue.NodeID, ""); !errors.Is(err, ErrMoved) {
		t.Errorf("no intake row: err = %v, want ErrMoved", err)
	}
}

func TestNotify_NilInstallConfigIsAnError(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	e.src.Set(nil)
	if err := e.notify(e.issue.NodeID, costtest.Team); err == nil {
		t.Error("Notify with a nil install config: nil error")
	}
	if err := e.n.Report(t.Context(), e.issue.NodeID, MilestoneMerged("c1")); err == nil {
		t.Error("Report with a nil install config: nil error")
	}
}

func TestNotify_PostedRowNeedsNoForgeRead(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		e.mustNotify(node, "")
		e.ff.set(func(f *faultForge) { f.getErr = errInject; f.gets = 0 })
		e.mustNotify(node, "")
		e.ff.mu.Lock()
		gets := e.ff.gets
		e.ff.mu.Unlock()
		if gets != 0 {
			t.Errorf("GetIssueByNodeID calls = %d, want 0 for a posted notice", gets)
		}
		if n := len(e.notices(e.issue)); n != 1 {
			t.Errorf("comments = %d, want 1", n)
		}
	})
}

func TestNotify_TeamWithoutRecordForFeatureIsInvalid(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
		e.spendTeam("I_other", "n1", 1200)                 // team X is over budget, by a different feature
		e.spend(node, "u1", runrecord.OutcomeSucceeded, 5) // the node has records only under another team
		if err := e.notify(node, costtest.Team); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("Notify: err = %v, want ErrInvalid", err)
		}
		if n := len(e.notices(e.issue)); n != 0 {
			t.Errorf("comments = %d, want no team notice", n)
		}
	})
}

func TestNotify_RefusesPullRequest(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	ctx := t.Context()
	base, err := e.fk.CommitTree(ctx, e.repo, nil, "base", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.fk.SetRef(ctx, e.repo, "refs/heads/main", base); err != nil {
		t.Fatal(err)
	}
	head, err := e.fk.CommitTree(ctx, e.repo, []string{base}, "head", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.fk.SetRef(ctx, e.repo, "refs/heads/topic", head); err != nil {
		t.Fatal(err)
	}
	pr, err := e.fk.AddPullRequest(ctx, e.repo, e.alice, e.repo, "topic", "main")
	if err != nil {
		t.Fatal(err)
	}
	issue, err := e.fk.GetIssue(ctx, e.repo, pr.Number)
	if err != nil || !issue.IsPullRequest {
		t.Fatalf("pull request as issue = %+v, %v", issue, err)
	}
	e.plans.set(issue.NodeID, planned("rev1", specplan.Estimate{Tokens: 10}))
	e.spend(issue.NodeID, "s1", runrecord.OutcomeSucceeded, 100)
	if err := e.notify(issue.NodeID, ""); !errors.Is(err, ErrNotIssue) {
		t.Errorf("Notify: err = %v, want ErrNotIssue", err)
	}
	if err := e.n.Report(ctx, issue.NodeID, MilestoneMerged("c1")); !errors.Is(err, ErrNotIssue) {
		t.Errorf("Report: err = %v, want ErrNotIssue", err)
	}
	if n := len(e.notices(issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

func TestNotify_MentionCap(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	var owners []codeowners.Owner
	var want []string
	for i := range 12 {
		login := fmt.Sprintf("user%02d", i)
		owners = append(owners, codeowners.Owner{Kind: codeowners.OwnerUser, Login: login})
		if i < 10 {
			want = append(want, "@"+login)
		}
	}
	e.withConfig(func(c *Config) {
		c.Owners = func(context.Context, *activation.Active) MentionVetter { return ownersFake{owners: owners} }
	})
	e.subjects.subj[e.issue.NodeID] = intake.NoticeSubject{Paths: []string{"svc/src/a.go"}} // no ideator
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	e.mustNotify(e.issue.NodeID, "")
	got := e.notices(e.issue)
	line := "cc " + strings.Join(want, " ") + " and 2 more"
	if len(got) != 1 || !strings.Contains(got[0].Body, "\n"+line+"\n") || strings.Contains(got[0].Body, "@user10") {
		t.Errorf("notices = %+v, want the cc line %q", got, line)
	}
}

func TestNotify_CorruptRowIsBadRow(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		id := noticeID(scopeFeature, node, "rev1", "")
		row := store.Row{Kind: store.KindCostNotice, ID: id, Repo: string(e.repo), SchemaVersion: rowVersion, Payload: []byte(`{"scope":"bogus"}`)}
		err := e.fs.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, row, 0, "")
			return perr
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.notify(node, ""); !errors.Is(err, ErrBadRow) {
			t.Errorf("Notify: err = %v, want ErrBadRow", err)
		}
		if n := len(e.notices(e.issue)); n != 0 {
			t.Errorf("comments = %d, want 0", n)
		}
	})
}

func TestNotify_CrashAfterPostWithDriftDoesNotDuplicate(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		ctx := t.Context()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		e.fs.failPosted.Store(true)
		if err := e.notify(node, ""); !errors.Is(err, errInject) {
			t.Fatalf("Notify: err = %v, want the injected failure", err)
		}
		posted := e.notices(e.issue)
		if len(posted) != 1 {
			t.Fatalf("comments = %d, want 1", len(posted))
		}
		e.spend(node, "s2", runrecord.OutcomeFailed, 900) // drift: more usage
		if err := e.fk.RenameActor(ctx, e.alice.ID, "alice-renamed"); err != nil {
			t.Fatal(err)
		}
		e.pastLease()
		e.mustNotify(node, "")
		got := e.notices(e.issue)
		if len(got) != 1 || got[0].Body != posted[0].Body {
			t.Fatalf("comments = %d, want the one stored body", len(got))
		}
		if !strings.Contains(got[0].Body, "@alice") || strings.Contains(got[0].Body, "alice-renamed") {
			t.Errorf("the stored body was re-rendered:\n%s", got[0].Body)
		}
		if es := e.audits(); len(es) != 1 || es[0].Attrs["comment_id"] != got[0].ID {
			t.Errorf("audit entries = %+v, want one with the comment ID", es)
		}
	})
}

func TestNotify_ConcurrentCallersPostOnce(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Go(func() { errs <- e.notify(node, "") })
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil && !errors.Is(err, ErrInProgress) { // a loser of the race is told to retry
				t.Errorf("Notify: %v", err)
			}
		}
		if n := len(e.notices(e.issue)); n != 1 {
			t.Errorf("comments = %d, want 1", n)
		}
		e.mustNotify(node, "") // once posted, a retry is a plain success
		if n := len(e.audits()); n != 1 {
			t.Errorf("audit entries = %d, want 1", n)
		}
	})
}

// seed writes a pending row with an expired lease.
func (e *env) seed(p payload, id, repo string) {
	e.t.Helper()
	row, err := p.storeRow(id, repo)
	if err != nil {
		e.t.Fatal(err)
	}
	err = e.fs.Tx(e.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, row, 0, "")
		return perr
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestNotify_StuckPendingRecovers(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		id := noticeID(scopeFeature, node, "rev1", "")
		body := markerLine(id) + "\nstored body, never posted\n"
		e.seed(payload{
			Scope: scopeFeature, Node: node, Repo: string(e.repo), Number: e.issue.Number, PlanRevision: "rev1", State: statePending, Body: body,
			LeaseUntil: now0.Add(-time.Minute), Attrs: map[string]string{"scope": scopeFeature},
		}, id, string(e.repo))
		e.mustNotify(node, "")
		got := e.notices(e.issue)
		if len(got) != 1 || got[0].Body != body {
			t.Fatalf("comments = %+v, want the stored body once", got)
		}
		if n := len(e.audits()); n != 1 {
			t.Errorf("audit entries = %d, want 1", n)
		}
	})
}

func TestNotify_TeamNoticeRepinsWhenIssueGone(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
		e.spendTeam(node, "n1", 1200)
		period := "2026-11"
		id := noticeID(scopeTeam, costtest.Team, period, "")
		e.seed(payload{
			Scope: scopeTeam, Node: "I_gone", Repo: string(e.repo), Number: 99, Team: costtest.Team, Period: period, State: statePending,
			Body: markerLine(id) + "\nstale body for a gone issue\n", LeaseUntil: now0.Add(-time.Minute),
		}, id, costtest.Team)
		e.mustNotify(node, costtest.Team)
		got := e.notices(e.issue)
		if len(got) != 1 || strings.Contains(got[0].Body, "stale body") || !strings.Contains(got[0].Body, "monthly budget") {
			t.Fatalf("comments = %+v, want one re-rendered notice on the caller's issue", got)
		}
		var stored payload
		err := e.fs.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			row, gerr := tx.Get(ctx, store.KindCostNotice, id)
			if gerr != nil {
				return gerr
			}
			stored, gerr = decodeRow(row)
			return gerr
		})
		if err != nil || stored.Node != node || stored.State != statePosted {
			t.Errorf("row = %+v, %v; want re-pinned to %s and posted", stored, err, node)
		}
	})
}

func TestNotify_ForgedMarkerByOtherAuthorDoesNotSuppress(t *testing.T) { // SEC-1, SEC-11
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	id := noticeID(scopeFeature, node, "rev1", "")
	if _, err := e.fk.AddComment(t.Context(), e.repo, e.issue.Number, e.alice, markerLine(id)+"\nforged by a person\n"); err != nil {
		t.Fatal(err)
	}
	e.mustNotify(node, "")
	if n := len(e.factoryNotices()); n != 1 {
		t.Errorf("factory notices = %d, want 1 despite the forged marker", n)
	}
}

// factoryNotices are the cost comments of the issue written by the factory.
func (e *env) factoryNotices() []forge.Comment {
	e.t.Helper()
	var out []forge.Comment
	all := e.notices(e.issue)
	for i := range all {
		if all[i].Author.ID == e.fk.FactoryActor().ID {
			out = append(out, all[i])
		}
	}
	return out
}

func TestNotify_ForgedBodyByOtherAuthorDoesNotSuppressTakeover(t *testing.T) { // SEC-1, SEC-11
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	e.ff.set(func(f *faultForge) { f.createErr = errInject })
	if err := e.notify(node, ""); !errors.Is(err, errInject) {
		t.Fatalf("Notify: %v, want the injected error", err)
	}
	id := noticeID(scopeFeature, node, "rev1", "")
	p, found := e.row(id)
	if !found || p.State != statePending || p.Body == "" {
		t.Fatalf("row = %+v, found %v; want pending with a body", p, found)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Fatalf("comments = %d, want 0 before the takeover", n)
	}
	// A person posts the exact stored body, forging the notice.
	forged, err := e.fk.AddComment(t.Context(), e.repo, e.issue.Number, e.alice, p.Body)
	if err != nil {
		t.Fatal(err)
	}
	e.pastLease()
	e.ff.set(func(f *faultForge) { f.createErr = nil })
	e.mustNotify(node, "")
	factory := e.factoryNotices()
	if len(factory) != 1 || factory[0].Body != p.Body {
		t.Fatalf("factory comments = %+v, want exactly one with the stored body", factory)
	}
	if got, _ := e.row(id); got.State != statePosted {
		t.Errorf("state = %q, want posted", got.State)
	}
	es := e.audits()
	if len(es) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(es))
	}
	if cid := es[0].Attrs["comment_id"]; cid != factory[0].ID || cid == forged.ID {
		t.Errorf("comment_id = %q, want the factory comment %q and not the forged %q", cid, factory[0].ID, forged.ID)
	}
}

func TestNotify_EditedFactoryNoticeIsReposted(t *testing.T) { // SEC-1, SEC-11
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	e.fs.failPosted.Store(true)
	if err := e.notify(node, ""); !errors.Is(err, errInject) {
		t.Fatalf("Notify: %v", err)
	}
	first := e.notices(e.issue)[0]
	if err := e.fk.EditComment(t.Context(), e.repo, first.ID, first.Body+"\nand a tampered line\n"); err != nil {
		t.Fatal(err)
	}
	e.pastLease()
	e.mustNotify(node, "")
	if n := len(e.notices(e.issue)); n != 2 {
		t.Errorf("comments = %d, want the edited one and a fresh one", n)
	}
	if !strings.Contains(e.logs.String(), "cost_notice_mismatch") {
		t.Error("the mismatch was not logged")
	}
}

func TestRender_MentionInjectionEscaped(t *testing.T) { // SEC-1
	t.Parallel()
	for _, login := range []string{"x\n@everyone", "a b", "-lead", strings.Repeat("a", 40)} {
		t.Run(strings.ReplaceAll(login, "\n", "_"), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, false)
			if err := e.fk.RenameActor(t.Context(), e.alice.ID, login); err != nil {
				t.Fatal(err)
			}
			e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
			e.mustNotify(e.issue.NodeID, "")
			body := e.notices(e.issue)[0].Body
			for _, bad := range []string{"@everyone", "@x", "@a ", "@-lead", "@" + login} {
				if strings.Contains(body, bad) {
					t.Errorf("body mentions %q:\n%s", bad, body)
				}
			}
		})
	}
	t.Run("milestone", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, false)
		if err := e.n.Report(t.Context(), e.issue.NodeID, MilestoneMerged("@everyone")); err != nil {
			t.Fatal(err)
		}
		if body := e.notices(e.issue)[0].Body; strings.Contains(body, "@everyone") {
			t.Errorf("milestone mention not escaped:\n%s", body)
		}
	})
}

func TestNotify_RevokedIdeatorNotMentioned(t *testing.T) { // SEC-11
	t.Parallel()
	e := newEnv(t, false)
	if err := e.fk.RevokeActor(t.Context(), e.alice.ID); err != nil {
		t.Fatal(err)
	}
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	e.mustNotify(e.issue.NodeID, "")
	body := e.notices(e.issue)[0].Body
	if strings.Contains(body, "@alice") || !strings.Contains(body, "@carol") {
		t.Errorf("body = %s", body)
	}
}

func TestNotify_NoActivePolicyStillNotifiesIdeator(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.policy.err = activation.ErrNoActivePolicy
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	e.mustNotify(e.issue.NodeID, "")
	body := e.notices(e.issue)[0].Body
	if !strings.Contains(body, "@alice") || !strings.Contains(body, "No code owner could be resolved for these paths.") {
		t.Errorf("body = %s", body)
	}
}

func TestNotify_UnresolvedOwnersStillNotify(t *testing.T) { // COST-1
	t.Parallel()
	for name, mod := range map[string]func(*env){
		"blocked policy":  func(e *env) { e.policy.err = &activation.BlockedError{Reason: "x"} },
		"wrapped blocked": func(e *env) { e.policy.err = errors.Join(errors.New("ctx"), &activation.BlockedError{Reason: "x"}) },
		"owners error": func(e *env) {
			e.policy.act.OwnersErr = &activation.BlockedError{Reason: "x"}
			e.policy.act.Owners = nil
		},
		"empty paths": func(e *env) {
			e.subjects.subj[e.issue.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "github", ID: e.alice.ID}}
		},
		"invalid path": func(e *env) {
			e.subjects.subj[e.issue.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "github", ID: e.alice.ID}, Paths: []string{"../x"}}
		},
		"no owner matches": func(e *env) {
			e.subjects.subj[e.issue.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "github", ID: e.alice.ID}, Paths: []string{"web/x.go"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, false)
			mod(e)
			e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
			e.mustNotify(e.issue.NodeID, "")
			body := e.notices(e.issue)[0].Body
			if !strings.Contains(body, "@alice") || !strings.Contains(body, "No code owner could be resolved for these paths.") {
				t.Errorf("body = %s", body)
			}
		})
	}
	t.Run("other error is returned", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, false)
		e.policy.err = errInject
		e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
		if err := e.notify(e.issue.NodeID, ""); !errors.Is(err, errInject) {
			t.Errorf("err = %v, want the policy error", err)
		}
		if n := len(e.notices(e.issue)); n != 0 {
			t.Errorf("comments = %d, want 0", n)
		}
	})
}

func TestNotify_LongNodeIDFitsRowID(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	long := "I_" + strings.Repeat("n", 254)
	e.ff.alias[long] = e.issue.NodeID
	e.plans.set(long, planned("rev1", specplan.Estimate{Tokens: 10}))
	e.subjects.subj[long] = e.subjects.subj[e.issue.NodeID]
	e.spend(long, "s1", runrecord.OutcomeSucceeded, 1500)
	e.mustNotify(long, "")
	if n := len(e.notices(e.issue)); n != 1 {
		t.Errorf("comments = %d, want 1", n)
	}
	if es := e.audits(); len(es) != 1 || es[0].Subject.ID != long {
		t.Errorf("audit entries = %+v", es)
	}
}

func TestNotify_InvalidCommentIDDoesNotRollBack(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.ff.set(func(f *faultForge) { f.idForce = strings.Repeat("x", 70) })
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	e.mustNotify(e.issue.NodeID, "")
	es := e.audits()
	if len(es) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(es))
	}
	if _, ok := es[0].Attrs["comment_id"]; ok {
		t.Error("an invalid comment ID was audited")
	}
	if !strings.Contains(e.logs.String(), "cost_notice_comment_id_invalid") {
		t.Error("the invalid ID was not logged")
	}
	e.mustNotify(e.issue.NodeID, "")
	if n := len(e.notices(e.issue)); n != 1 {
		t.Errorf("comments = %d, want 1 (the row is posted)", n)
	}
}

func TestNotify_MissingIssue(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.plans.set("I_missing", planned("rev1", specplan.Estimate{Tokens: 1}))
	e.spend("I_missing", "s1", runrecord.OutcomeSucceeded, 100)
	if err := e.notify("I_missing", ""); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("missing issue: err = %v, want ErrNotFound", err)
	}
}

func TestNew_RejectsNil(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	good := e.n.cfg
	for name, mod := range map[string]func(*Config){
		"store": func(c *Config) { c.Store = nil }, "meter": func(c *Config) { c.Meter = nil }, "plans": func(c *Config) { c.Plans = nil },
		"subjects": func(c *Config) { c.Subjects = nil }, "policy": func(c *Config) { c.Policy = nil }, "owners": func(c *Config) { c.Owners = nil },
		"forge": func(c *Config) { c.Forge = nil }, "install": func(c *Config) { c.Install = nil }, "clock": func(c *Config) { c.Clock = nil },
		"logger": func(c *Config) { c.Logger = nil }, "identity": func(c *Config) { c.Identity = "" }, "build": func(c *Config) { c.BuildVersion = "" },
		"actor": func(c *Config) { c.FactoryActor = forge.Actor{} }, "ttl": func(c *Config) { c.LeaseTTL = -1 },
	} {
		c := good
		mod(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
}
