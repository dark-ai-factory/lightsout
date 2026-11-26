// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/cost/costtest"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// row reads the payload of a cost-notice row.
func (e *env) row(id string) (p payload, found bool) {
	e.t.Helper()
	err := e.fs.Tx(e.t.Context(), func(ctx context.Context, tx store.Txn) error {
		r, gerr := tx.Get(ctx, store.KindCostNotice, id)
		if errors.Is(gerr, store.ErrNotFound) {
			return nil
		}
		if gerr != nil {
			return gerr
		}
		found = true
		var derr error
		p, derr = decodeRow(r)
		return derr
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return p, found
}

// seedTeam seeds a pending team row, past its lease, pinned to issue.
func (e *env) seedTeam(issue forge.Issue, body string) string {
	e.t.Helper()
	id := noticeID(scopeTeam, costtest.Team, "2026-11", "")
	e.seed(payload{
		Scope: scopeTeam, Node: issue.NodeID, Repo: string(issue.Repo), Number: issue.Number, Team: costtest.Team, Period: "2026-11",
		State: statePending, Body: markerLine(id) + "\n" + body + "\n", LeaseUntil: now0.Add(-time.Minute),
	}, id, costtest.Team)
	return id
}

// otherIssue is a second issue of the repo with a bound intake row.
func (e *env) otherIssue(title string) forge.Issue {
	e.t.Helper()
	i, err := e.fk.AddIssue(e.t.Context(), e.repo, e.alice, title, "x")
	if err != nil {
		e.t.Fatal(err)
	}
	e.subjects.subj[i.NodeID] = intake.NoticeSubject{Ideator: &intake.Person{Forge: "github", ID: e.alice.ID}}
	return i
}

func TestNotify_IncompleteCommentListDoesNotBlockTakeover(t *testing.T) { // COST-1, SEC-1
	t.Parallel()
	t.Run("team notice", func(t *testing.T) {
		t.Parallel()
		eachBackend(t, func(t *testing.T, e *env) {
			t.Helper()
			pinned := e.otherIssue("pinned")
			caller := e.issue
			e.plans.set(caller.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
			e.spendTeam(caller.NodeID, "n1", 1200)
			id := e.seedTeam(pinned, "stored team body")
			e.ff.set(func(f *faultForge) { f.listErr, f.listErrIssue = forge.ErrIncomplete, pinned.Number })
			e.mustNotify(caller.NodeID, costtest.Team)
			got := e.notices(pinned)
			if len(got) != 1 || !strings.Contains(got[0].Body, "stored team body") {
				t.Fatalf("comments on the pinned issue = %+v, want the stored body once", got)
			}
			if p, _ := e.row(id); p.State != statePosted {
				t.Errorf("row state = %q, want posted", p.State)
			}
			if n := len(e.audits()); n != 1 {
				t.Errorf("audit entries = %d, want 1", n)
			}
			if !strings.Contains(e.logs.String(), "cost_notice_dedup_incomplete") {
				t.Errorf("no cost_notice_dedup_incomplete warning in the log")
			}
		})
	})
	t.Run("feature notice", func(t *testing.T) {
		t.Parallel()
		eachBackend(t, func(t *testing.T, e *env) {
			t.Helper()
			node := e.issue.NodeID
			e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
			id := noticeID(scopeFeature, node, "rev1", "")
			e.seed(payload{
				Scope: scopeFeature, Node: node, Repo: string(e.repo), Number: e.issue.Number, PlanRevision: "rev1", State: statePending,
				Body: markerLine(id) + "\nstored feature body\n", LeaseUntil: now0.Add(-time.Minute),
			}, id, string(e.repo))
			e.ff.set(func(f *faultForge) { f.listErr = forge.ErrIncomplete })
			e.mustNotify(node, "")
			if got := e.notices(e.issue); len(got) != 1 || !strings.Contains(got[0].Body, "stored feature body") {
				t.Fatalf("comments = %+v, want the stored body once", got)
			}
			if p, _ := e.row(id); p.State != statePosted || len(e.audits()) != 1 {
				t.Errorf("row = %+v, audits = %d; want posted with one audit record", p, len(e.audits()))
			}
		})
	})
}

func TestNotify_OtherListErrorOnTakeoverIsReturnedAndReleases(t *testing.T) { // COST-1, SEC-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	id := noticeID(scopeFeature, node, "rev1", "")
	e.seed(payload{
		Scope: scopeFeature, Node: node, Repo: string(e.repo), Number: e.issue.Number, PlanRevision: "rev1", State: statePending,
		Body: markerLine(id) + "\nstored\n", LeaseUntil: now0.Add(-time.Minute),
	}, id, string(e.repo))
	e.ff.set(func(f *faultForge) { f.listErr = errInject })
	if err := e.notify(node, ""); !errors.Is(err, errInject) {
		t.Fatalf("err = %v, want errInject", err)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
	if p, _ := e.row(id); p.State != statePending || p.LeaseUntil.After(e.clock.Now()) {
		t.Errorf("row = %+v, want pending with a released lease", p)
	}
}

func TestNotify_FreshCreateNeverListsComments(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.spend(e.issue.NodeID, "s1", runrecord.OutcomeSucceeded, 1500)
	e.ff.set(func(f *faultForge) { f.listErr = errInject }) // would fail the notice if it were read
	e.mustNotify(e.issue.NodeID, "")
	e.ff.mu.Lock()
	lists := e.ff.lists
	e.ff.mu.Unlock()
	if lists != 0 {
		t.Errorf("ListComments calls = %d, want 0", lists)
	}
	if n := len(e.notices(e.issue)); n != 1 {
		t.Errorf("comments = %d, want 1", n)
	}
}

func TestNotify_PendingRowOfMovedIssueIsNotPostedInNewRepo(t *testing.T) { // COST-1, SEC-10
	t.Parallel()
	setup := func(t *testing.T) (*env, string, forge.Issue) {
		t.Helper()
		e := newEnv(t, false)
		node := e.issue.NodeID
		e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
		id := noticeID(scopeFeature, node, "rev1", "")
		e.seed(payload{
			Scope: scopeFeature, Node: node, Repo: string(e.repo), Number: e.issue.Number, PlanRevision: "rev1", State: statePending,
			Body: markerLine(id) + "\ncc @alice stored for repo A\n", LeaseUntil: now0.Add(-time.Minute),
		}, id, string(e.repo))
		r9, err := e.fk.AddRepo(t.Context(), "r9", true)
		if err != nil {
			t.Fatal(err)
		}
		moved, err := e.fk.AddIssue(t.Context(), r9, e.alice, "moved", "x")
		if err != nil {
			t.Fatal(err)
		}
		e.ff.set(func(f *faultForge) { f.alias[node] = moved.NodeID })
		return e, id, moved
	}
	t.Run("not adopted", func(t *testing.T) {
		t.Parallel()
		e, id, moved := setup(t)
		e.subjects.repos = map[string]forge.RepoID{e.issue.NodeID: e.repo} // intake still has the old repo
		if err := e.notify(e.issue.NodeID, ""); !errors.Is(err, ErrMoved) {
			t.Fatalf("err = %v, want ErrMoved", err)
		}
		if n := len(e.notices(moved)); n != 0 {
			t.Errorf("comments in the new repo = %d, want 0", n)
		}
		if p, _ := e.row(id); p.State != statePending || !strings.Contains(p.Body, "@alice") {
			t.Errorf("row = %+v, want it untouched", p)
		}
	})
	t.Run("adopted", func(t *testing.T) { // intake rebound the issue: Current in B
		t.Parallel()
		e, id, moved := setup(t)
		e.mustNotify(e.issue.NodeID, "")
		got := e.notices(moved)
		if len(got) != 1 || strings.Contains(got[0].Body, "stored for repo A") || !strings.Contains(got[0].Body, "@alice") {
			t.Fatalf("comments in the new repo = %+v, want one re-rendered body", got)
		}
		if p, _ := e.row(id); p.State != statePosted || p.Repo != string(moved.Repo) || p.Number != moved.Number {
			t.Errorf("row = %+v, want posted and bound to the new issue", p)
		}
	})
}

func TestNotify_TeamRowOfMovedIssueRepinsToCurrentCaller(t *testing.T) { // COST-1, SEC-10
	t.Parallel()
	e := newEnv(t, false)
	caller := e.otherIssue("caller")
	e.subjects.subj[caller.NodeID] = intake.NoticeSubject{} // no ideator, no paths
	e.plans.set(caller.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(caller.NodeID, "n1", 1200)
	// The stored issue is e.issue, whose intake row is still of another repo, so it is not current.
	id := e.seedTeam(e.issue, "cc @alice original issue mentions")
	e.subjects.repos = map[string]forge.RepoID{e.issue.NodeID: "elsewhere"}
	e.mustNotify(caller.NodeID, costtest.Team)
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments on the stale issue = %d, want 0", n)
	}
	got := e.notices(caller)
	if len(got) != 1 || strings.Contains(got[0].Body, "@alice") || strings.Contains(got[0].Body, "original issue") {
		t.Fatalf("comments on the caller = %+v, want one fresh body without the original mentions", got)
	}
	if p, _ := e.row(id); p.Node != caller.NodeID || p.State != statePosted {
		t.Errorf("row = %+v, want re-pinned and posted", p)
	}
	// A caller that is not current cannot take the row.
	e2 := newEnv(t, false)
	c2 := e2.otherIssue("caller")
	e2.plans.set(c2.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e2.spendTeam(c2.NodeID, "n1", 1200)
	e2.seedTeam(e2.issue, "stored")
	e2.subjects.repos = map[string]forge.RepoID{e2.issue.NodeID: "elsewhere", c2.NodeID: "elsewhere"}
	if err := e2.notify(c2.NodeID, costtest.Team); !errors.Is(err, ErrMoved) {
		t.Errorf("non-current caller: err = %v, want ErrMoved", err)
	}
}

func TestRow_MissingRepoOrNumberIsBadRow(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	id := noticeID(scopeFeature, node, "rev1", "")
	for name, mod := range map[string]func(*payload){
		"no repo":   func(p *payload) { p.Repo = "" },
		"no number": func(p *payload) { p.Number = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := payload{
				Scope: scopeFeature, Node: node, Repo: string(e.repo), Number: e.issue.Number, PlanRevision: "rev1", State: statePending,
				Body: markerLine(id) + "\nx\n", LeaseUntil: now0.Add(-time.Minute),
			}
			mod(&p)
			if err := p.check(); !errors.Is(err, ErrBadRow) {
				t.Errorf("check: err = %v, want ErrBadRow", err)
			}
		})
	}
}

func TestNotify_TeamBreachAtMonthBoundaryPostsOldMonth(t *testing.T) { // COST-1
	t.Parallel()
	eachBackend(t, func(t *testing.T, e *env) {
		t.Helper()
		node := e.issue.NodeID
		e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
		e.clock.Set(time.Date(2026, time.November, 30, 23, 59, 59, 0, time.UTC))
		e.spendTeam(node, "n1", 1200)
		e.clock.Set(time.Date(2026, time.December, 1, 0, 0, 1, 0, time.UTC))
		if err := e.n.Notify(t.Context(), node, cost.Charge{Team: costtest.Team, Period: "2026-11"}); err != nil {
			t.Fatal(err)
		}
		if got := e.notices(e.issue); len(got) != 1 || !strings.Contains(got[0].Body, "2026-11") {
			t.Fatalf("notices = %+v, want the 2026-11 notice", got)
		}
	})
}

func TestNotify_FailedTeamPostRetriedNextMonthPostsOnce(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(node, "n1", 1200)
	charge := cost.Charge{Team: costtest.Team, Period: "2026-11"}
	e.ff.set(func(f *faultForge) { f.createErr = errInject })
	if err := e.n.Notify(t.Context(), node, charge); !errors.Is(err, errInject) {
		t.Fatalf("first: err = %v, want errInject", err)
	}
	e.ff.set(func(f *faultForge) { f.createErr = nil })
	e.clock.Set(time.Date(2026, time.December, 2, 9, 0, 0, 0, time.UTC))
	for range 2 {
		if err := e.n.Notify(t.Context(), node, charge); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.notices(e.issue); len(got) != 1 || !strings.Contains(got[0].Body, "2026-11") {
		t.Errorf("notices = %+v, want the 2026-11 notice once", got)
	}
}

func TestRecordSession_ReplayByOtherFeatureChargesNoForeignTeam(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	a, b := e.issue.NodeID, e.otherIssue("b").NodeID
	e.plans.set(a, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.plans.set(b, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	end := cost.SessionEnd{RequestID: "shared", Outcome: runrecord.OutcomeSucceeded, Tokens: 1200}
	if _, err := e.meter.RecordSession(t.Context(), cost.Attribution{Repo: costtest.Listed, Feature: a}, end); err != nil {
		t.Fatal(err)
	}
	got, err := e.meter.RecordSession(t.Context(), cost.Attribution{Repo: costtest.Listed, Feature: b}, end)
	if err != nil || got.Repeats != 1 || len(got.Charges) != 0 {
		t.Fatalf("replay: %+v, %v; want a repeat with no charge", got, err)
	}
	for _, c := range got.Charges {
		if err := e.n.Notify(t.Context(), b, c); err != nil {
			t.Errorf("Notify: %v", err)
		}
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

func TestNotify_ChargeOutOfPeriodOrMalformedIsInvalid(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(node, "n1", 1200) // November
	e.clock.Set(time.Date(2026, time.December, 3, 9, 0, 0, 0, time.UTC))
	dec := e.otherIssue("december")
	e.plans.set(dec.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(dec.NodeID, "d1", 1200) // the team is over in December too, but this feature only spent then
	e.spendTeam(node, "d2", 1)
	nov := cost.Charge{Team: costtest.Team, Period: "2026-11"}
	if err := e.n.Notify(t.Context(), dec.NodeID, nov); !errors.Is(err, runrecord.ErrInvalid) {
		t.Errorf("December-only feature with a November charge: err = %v, want ErrInvalid", err)
	}
	for _, c := range []cost.Charge{
		{Team: costtest.Team, Period: "2026-13"}, {Team: costtest.Team, Period: "nov"}, {Team: costtest.Team}, {Period: "2026-11"},
	} {
		if err := e.n.Notify(t.Context(), node, c); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("charge %+v: err = %v, want ErrInvalid", c, err)
		}
	}
	if n := len(e.notices(e.issue)) + len(e.notices(dec)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

func TestNotify_MalformedChargeIsRejectedBeforeAnySideEffect(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.plans.set(node, planned("rev1", specplan.Estimate{Tokens: 10}))
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500) // over the estimate
	for _, c := range []cost.Charge{
		{Team: costtest.Team, Period: "2026-13"}, {Team: costtest.Team, Period: "nov"}, {Team: costtest.Team}, {Period: "2026-11"},
	} {
		if err := e.n.Notify(t.Context(), node, c); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("charge %+v: err = %v, want ErrInvalid", c, err)
		}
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
	e.mustNotify(node, "") // the zero charge still posts the feature notice
	if n := len(e.notices(e.issue)); n != 1 {
		t.Errorf("comments = %d, want 1", n)
	}
}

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

func TestNotify_CreateLeaseIsMeasuredFromTheWrite(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	node := e.issue.NodeID
	e.spend(node, "s1", runrecord.OutcomeSucceeded, 1500)
	var once sync.Once
	e.subjects.hook = func() { once.Do(func() { e.clock.Advance(DefaultLeaseTTL + time.Second) }) }
	e.mustNotify(node, "")
	p, found := e.row(noticeID(scopeFeature, node, "rev1", ""))
	if !found {
		t.Fatal("no row")
	}
	if want := e.clock.Now().Add(DefaultLeaseTTL); !p.LeaseUntil.Equal(want) {
		t.Errorf("LeaseUntil = %v, want %v (measured from the write, after the slow render)", p.LeaseUntil, want)
	}
}

func TestNotify_EmptyNodeWithTeamChargeMakesNoCalls(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.spendTeam(e.issue.NodeID, "n1", 1200)
	if err := e.n.Notify(t.Context(), "", e.charge(costtest.Team)); !errors.Is(err, runrecord.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	e.ff.mu.Lock()
	gets := e.ff.gets
	e.ff.mu.Unlock()
	if gets != 0 {
		t.Errorf("GetIssueByNodeID calls = %d, want 0", gets)
	}
	if _, found := e.row(noticeID(scopeTeam, costtest.Team, e.charge(costtest.Team).Period, "")); found {
		t.Error("a row was written")
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}

// errTotals fails the team query.
type errTotals struct{ Totals }

func (errTotals) Team(context.Context, string, time.Time, time.Time) (runrecord.Totals, error) {
	return runrecord.Totals{}, errInject
}

func TestNotify_TeamTotalsErrorIsReturned(t *testing.T) { // COST-1
	t.Parallel()
	e := newEnv(t, false)
	e.plans.set(e.issue.NodeID, planned("rev1", specplan.Estimate{Tokens: 1e9, GPUSeconds: 1e9, CIMinutes: 1e9}))
	e.spendTeam(e.issue.NodeID, "n1", 1200)
	e.withConfig(func(c *Config) { c.Meter = errTotals{Totals: c.Meter} })
	if err := e.notify(e.issue.NodeID, costtest.Team); !errors.Is(err, errInject) {
		t.Fatalf("err = %v, want errInject", err)
	}
	if n := len(e.notices(e.issue)); n != 0 {
		t.Errorf("comments = %d, want 0", n)
	}
}
