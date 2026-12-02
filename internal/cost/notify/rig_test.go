// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/cost/costtest"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/runrecord/memrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

var (
	now0      = time.Date(2026, time.November, 15, 10, 0, 0, 0, time.UTC)
	errInject = errors.New("injected failure")
)

// fakePlans answers Plan from a literal per node.
type fakePlans struct {
	mu    sync.Mutex
	views map[string]intake.PlanView
	errs  map[string]error
	calls int
}

func (f *fakePlans) Plan(_ context.Context, node string) (intake.PlanView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if err := f.errs[node]; err != nil {
		return intake.PlanView{}, err
	}
	if pv, ok := f.views[node]; ok {
		return pv, nil
	}
	return intake.PlanView{}, intake.ErrStaleDraft
}

func (f *fakePlans) set(node string, pv intake.PlanView) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.views[node] = pv
}

func planned(rev string, est specplan.Estimate) intake.PlanView {
	return intake.PlanView{State: "planned", Revision: rev, Plan: &specplan.Plan{}, Standing: true, Estimate: est}
}

// fakeSubjects answers NoticeSubject from a literal per node. Like the real one it answers for the issue where its row
// was written: a node with an entry in repos is empty when the issue now lives in another repo.
type fakeSubjects struct {
	mu    sync.Mutex
	subj  map[string]intake.NoticeSubject
	repos map[string]forge.RepoID
	// hook runs at the start of every read, outside the lock.
	hook func()
}

func (f *fakeSubjects) NoticeSubject(_ context.Context, issue forge.Issue) (intake.NoticeSubject, error) {
	if f.hook != nil {
		f.hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.subj[issue.NodeID]
	if !ok {
		return intake.NoticeSubject{}, store.ErrNotFound
	}
	if r, pinned := f.repos[issue.NodeID]; pinned && r != issue.Repo {
		return intake.NoticeSubject{}, nil
	}
	s.Current = true
	return s, nil
}

// ownersFake is a MentionVetter that answers a literal.
type ownersFake struct {
	owners []codeowners.Owner
	err    error
}

func (f ownersFake) MentionableOwners(context.Context, []string) ([]codeowners.Owner, error) {
	return f.owners, f.err
}

// recordingStore records the kind of every Put made through its transactions.
type recordingStore struct {
	store.Store
	mu    sync.Mutex
	kinds []store.Kind
}

func (r *recordingStore) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	return r.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error { return fn(ctx, &recordingTxn{Txn: tx, r: r}) })
}

type recordingTxn struct {
	store.Txn
	r *recordingStore
}

func (t *recordingTxn) Put(ctx context.Context, row store.Row, expect store.Version, rev string) (store.Version, error) {
	t.r.mu.Lock()
	t.r.kinds = append(t.r.kinds, row.Kind)
	t.r.mu.Unlock()
	return t.Txn.Put(ctx, row, expect, rev)
}

type fakePolicy struct {
	mu  sync.Mutex
	act *activation.Active
	err error
}

func (f *fakePolicy) Active(context.Context, forge.RepoID) (*activation.Active, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.act, f.err
}

// faultForge wraps the fake: a failing or odd CreateComment, and node aliases.
type faultForge struct {
	*fake.Forge
	mu        sync.Mutex
	createErr error
	idForce   string
	creates   int
	getErr    error
	gets      int
	// listErr fails ListComments of listErrIssue (any issue if 0); lists counts the calls.
	listErr      error
	listErrIssue int
	lists        int
	alias        map[string]string // alias node -> real node
	// actorMod, when set, rewrites what GetActor returns.
	actorMod func(forge.Actor) forge.Actor
}

func (f *faultForge) GetActor(ctx context.Context, id string) (forge.Actor, error) {
	a, err := f.Forge.GetActor(ctx, id)
	f.mu.Lock()
	mod := f.actorMod
	f.mu.Unlock()
	if err == nil && mod != nil {
		a = mod(a)
	}
	return a, err
}

func (f *faultForge) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	f.mu.Lock()
	err, id := f.createErr, f.idForce
	f.mu.Unlock()
	if err != nil {
		return forge.Comment{}, err
	}
	c, cerr := f.Forge.CreateComment(ctx, repo, issue, body)
	if cerr == nil {
		f.mu.Lock()
		f.creates++
		f.mu.Unlock()
		if id != "" {
			c.ID = id
		}
	}
	return c, cerr
}

func (f *faultForge) ListComments(ctx context.Context, repo forge.RepoID, issue int) ([]forge.Comment, error) {
	f.mu.Lock()
	f.lists++
	lerr := f.listErr
	if f.listErrIssue != 0 && f.listErrIssue != issue {
		lerr = nil
	}
	f.mu.Unlock()
	if lerr != nil {
		return nil, lerr
	}
	return f.Forge.ListComments(ctx, repo, issue)
}

func (f *faultForge) GetIssueByNodeID(ctx context.Context, node string) (forge.Issue, error) {
	f.mu.Lock()
	f.gets++
	gerr := f.getErr
	f.mu.Unlock()
	if gerr != nil {
		return forge.Issue{}, gerr
	}
	if target, ok := f.alias[node]; ok {
		i, err := f.Forge.GetIssueByNodeID(ctx, target)
		i.NodeID = node
		return i, err
	}
	return f.Forge.GetIssueByNodeID(ctx, node)
}

func (f *faultForge) set(mod func(*faultForge)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mod(f)
}

// faultStore fails the first Put of a posted cost-notice row after it is armed.
type faultStore struct {
	store.Store
	failPosted atomic.Bool
}

func (f *faultStore) Tx(ctx context.Context, fn func(context.Context, store.Txn) error) error {
	return f.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error { return fn(ctx, &faultTxn{Txn: tx, f: f}) })
}

type faultTxn struct {
	store.Txn
	f *faultStore
}

func (t *faultTxn) Put(ctx context.Context, row store.Row, expect store.Version, rev string) (store.Version, error) {
	if row.Kind == store.KindCostNotice && bytes.Contains(row.Payload, []byte(`"state":"posted"`)) && t.f.failPosted.CompareAndSwap(true, false) {
		return 0, errInject
	}
	return t.Txn.Put(ctx, row, expect, rev)
}

type env struct {
	t        *testing.T
	fk       *fake.Forge
	ff       *faultForge
	fs       *faultStore
	meter    *cost.Meter
	n        *Notifier
	clock    *costtest.Clock
	src      *costtest.Source
	plans    *fakePlans
	subjects *fakeSubjects
	policy   *fakePolicy
	repo     forge.RepoID
	issue    forge.Issue
	alice    forge.Actor
	carol    forge.Actor
	logs     *bytes.Buffer
}

const codeownersText = "/svc/ @carol @acme/core @other/core @acme/readonly dev@example.com\n"

// newEnv builds the rig over the in-memory store, or over PostgreSQL when pg is set.
func newEnv(t *testing.T, pg bool) *env {
	t.Helper()
	ctx := t.Context()
	e := &env{t: t, clock: costtest.NewClock(now0), logs: &bytes.Buffer{}}
	e.fk = fake.New(e.clock.Now)
	e.ff = &faultForge{Forge: e.fk, alias: map[string]string{}}
	var err error
	if e.repo, err = e.fk.AddRepo(ctx, "app", true); err != nil {
		t.Fatal(err)
	}
	if e.alice, err = e.fk.AddActor(ctx, "alice", forge.ActorUser); err != nil {
		t.Fatal(err)
	}
	if e.carol, err = e.fk.AddActor(ctx, "carol", forge.ActorUser); err != nil {
		t.Fatal(err)
	}
	for org, team := range map[string]string{"acme": "core", "other": "core"} {
		if err = e.fk.SetTeam(ctx, org, team, forge.PrivacyVisible); err != nil {
			t.Fatal(err)
		}
		if err = e.fk.SetTeamRepoPermission(ctx, e.repo, org, team, forge.PermWrite); err != nil {
			t.Fatal(err)
		}
	}
	if err = e.fk.SetTeam(ctx, "acme", "readonly", forge.PrivacyVisible); err != nil {
		t.Fatal(err)
	}
	if err = e.fk.SetTeamRepoPermission(ctx, e.repo, "acme", "readonly", forge.PermRead); err != nil {
		t.Fatal(err)
	}
	if e.issue, err = e.fk.AddIssue(ctx, e.repo, e.alice, "Add a widget", "please"); err != nil {
		t.Fatal(err)
	}
	sha, err := e.fk.CommitTree(ctx, e.repo, nil, "c", []gittree.Entry{{Path: ".github/CODEOWNERS", Mode: gittree.ModeBlob, Data: []byte(codeownersText)}})
	if err != nil {
		t.Fatal(err)
	}
	file, err := codeowners.Load(ctx, e.fk, e.repo, sha)
	if err != nil {
		t.Fatal(err)
	}
	e.policy = &fakePolicy{act: &activation.Active{Revision: sha, Generation: 1, Owners: file}}
	e.plans = &fakePlans{views: map[string]intake.PlanView{}, errs: map[string]error{}}
	e.plans.set(e.issue.NodeID, planned("rev1", specplan.Estimate{Tokens: 1000, GPUSeconds: 100, CIMinutes: 10}))
	e.subjects = &fakeSubjects{subj: map[string]intake.NoticeSubject{
		e.issue.NodeID: {Ideator: &intake.Person{Forge: "github", ID: e.alice.ID}, Paths: []string{"svc/src/a.go"}},
	}}
	e.src = costtest.NewSource(costtest.Install(t, true))
	var st store.Store
	var led runrecord.Ledger
	if pg {
		p := costtest.OpenPG(t, e.clock.Now)
		st, led = p, p.RunRecords()
	} else {
		ms, merr := memstore.New(e.clock.Now)
		if merr != nil {
			t.Fatal(merr)
		}
		st, led = ms, memrecord.New()
	}
	e.fs = &faultStore{Store: st}
	logger := slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if e.meter, err = cost.New(cost.Config{Ledger: led, Install: e.src, Clock: e.clock.Now, Logger: logger}); err != nil {
		t.Fatal(err)
	}
	e.n, err = New(Config{
		Store: e.fs, Meter: e.meter, Plans: e.plans, Subjects: e.subjects, Policy: e.policy, Owners: OwnersFrom(e.fk),
		Forge: e.ff, Install: e.src, Clock: e.clock.Now, Identity: "lightsout-cost", BuildVersion: "test-1",
		FactoryActor: e.fk.FactoryActor(), Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// eachBackend runs fn on the in-memory store and, with LIGHTSOUT_TEST_POSTGRES_URL set, on PostgreSQL.
func eachBackend(t *testing.T, fn func(t *testing.T, e *env)) {
	t.Helper()
	t.Run("mem", func(t *testing.T) {
		t.Parallel()
		fn(t, newEnv(t, false))
	})
	t.Run("pg", func(t *testing.T) {
		costtest.PGBase(t)
		fn(t, newEnv(t, true))
	})
}

// spend records a session for the feature of the issue (unlisted repo team, so no team budget applies).
func (e *env) spend(node, req string, outcome runrecord.Outcome, tokens int64) {
	e.t.Helper()
	_, err := e.meter.RecordSession(e.t.Context(), cost.Attribution{Repo: "777", Feature: node, Change: "c1", PlanRevision: "rev1", Role: "coder"},
		cost.SessionEnd{RequestID: req, Outcome: outcome, Tokens: tokens, GPUSeconds: 1})
	if err != nil {
		e.t.Fatal(err)
	}
}

// spendTeam records a session charged to the listed team (repo 111).
func (e *env) spendTeam(node, req string, tokens int64) {
	e.t.Helper()
	_, err := e.meter.RecordSession(e.t.Context(), cost.Attribution{Repo: costtest.Listed, Feature: node},
		cost.SessionEnd{RequestID: req, Outcome: runrecord.OutcomeSucceeded, Tokens: tokens})
	if err != nil {
		e.t.Fatal(err)
	}
}

// notices are the cost comments on an issue.
func (e *env) notices(issue forge.Issue) []forge.Comment {
	e.t.Helper()
	cs, err := e.fk.ListComments(e.t.Context(), issue.Repo, issue.Number)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []forge.Comment
	for i := range cs {
		if strings.HasPrefix(cs[i].Body, "<!-- lightsout:cost:") {
			out = append(out, cs[i])
		}
	}
	return out
}

// audits are the cost audit entries.
func (e *env) audits() []audit.Entry {
	e.t.Helper()
	es, err := e.fs.Decisions().Read(e.t.Context(), 1, 1000)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []audit.Entry
	for i := range es {
		if es[i].Target == "cost-over-budget" || es[i].Target == "cost-report" {
			out = append(out, es[i])
		}
	}
	return out
}

// charge is the charge of team in the month of the clock now.
func (e *env) charge(team string) cost.Charge {
	if team == "" {
		return cost.Charge{}
	}
	return cost.Charge{Team: team, Period: e.clock.Now().UTC().Format("2006-01")}
}

func (e *env) notify(node, team string) error { return e.n.Notify(e.t.Context(), node, e.charge(team)) }

func (e *env) mustNotify(node, team string) {
	e.t.Helper()
	if err := e.notify(node, team); err != nil {
		e.t.Fatalf("Notify: %v", err)
	}
}

func (e *env) pastLease() { e.clock.Advance(DefaultLeaseTTL + time.Second) }

// withConfig rebuilds the notifier from its configuration after mod.
func (e *env) withConfig(mod func(*Config)) {
	e.t.Helper()
	cfg := e.n.cfg
	mod(&cfg)
	n, err := New(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.n = n
}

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
