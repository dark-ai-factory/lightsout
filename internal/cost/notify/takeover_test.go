// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/cost/costtest"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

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
