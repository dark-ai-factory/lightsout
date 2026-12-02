// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

const (
	forgeName    = "fake"
	installation = "inst-1"
	buildVer     = "test-build"
)

// ---- stores ----

type storeMaker func(t *testing.T, clock func() time.Time) store.Store

func memStore(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	st, err := memstore.New(clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// openPG creates a database of its own, migrates it and opens a store on it.
func openPG(t *testing.T, base string, clock func() time.Time) store.Store {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_i_" + hex.EncodeToString(b[:])
	admin, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatalf("connect to PostgreSQL: %v", err)
	}
	if _, err = admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	if err = pgstore.Migrate(t.Context(), u.String(), ""); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := pgstore.Open(t.Context(), pgstore.Config{
		URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler), MaxConns: 4, ReservedConns: 1, HoldoutConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// ---- fakes ----

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// testRefineSecret is the refine-key secret of every test install.
var testRefineSecret = []byte("0123456789abcdef0123456789abcdef")

// refiner records refinement requests and is idempotent on the key, as the real one must be.
type refiner struct {
	mu   sync.Mutex
	reqs []intake.RefineRequest // every request that was not a repeat of a key
	keys map[string]bool
	err  error
}

func (r *refiner) RequestRefinement(_ context.Context, req intake.RefineRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	if r.keys == nil {
		r.keys = map[string]bool{}
	}
	if r.keys[req.Key] {
		return nil // idempotent on the key, as the real refiner must be: the work is not started twice
	}
	r.keys[req.Key] = true
	r.reqs = append(r.reqs, req)
	return nil
}

func (r *refiner) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

// last returns the key of the latest request for the node.
func (r *refiner) last(node string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range slices.Backward(r.reqs) {
		if q.NodeID == node {
			return q.Key
		}
	}
	return ""
}

// policies is a fake intake.Policies over a compiled policy. A test sets the policy and its generation, or an error.
type policies struct {
	mu    sync.Mutex
	ap    *activation.ActivePolicy
	err   error
	calls int
	// onTxGeneration, when set, runs when a transaction reads the generation, before it is read: a test moves the
	// policy there, between the handling of a command and its transaction.
	onTxGeneration func()
}

func (p *policies) FenceGenerationTx(_ context.Context, _ store.Txn, _ forge.RepoID) (int, error) {
	p.mu.Lock()
	hook := p.onTxGeneration
	p.onTxGeneration = nil
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ap == nil {
		return 0, nil
	}
	return p.ap.Generation, nil
}

func (p *policies) ActivePolicy(_ context.Context, _ forge.RepoID) (*activation.ActivePolicy, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	if p.ap == nil {
		return nil, activation.ErrNoActivePolicy
	}
	cp := *p.ap
	return &cp, nil
}

func (p *policies) setErr(err error) {
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
}

func (p *policies) set(t *testing.T, generation int, contracts ...contractAt) {
	t.Helper()
	parser, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	var cs []*contract.Contract
	for _, c := range contracts {
		parsed, perr := parser.Parse(c.dir, []byte("apiVersion: factory/v1alpha1\nkind: Contract\n"+c.yaml))
		if perr != nil {
			t.Fatalf("parse contract %q: %v", c.dir, perr)
		}
		cs = append(cs, parsed)
	}
	rev := strings.Repeat("a", 39) + strconv.Itoa(generation%10)
	set, err := contract.NewSet(rev, cs...)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := contract.Compile(set, testBaseline(), contract.Defaults{SwitchStaleDays: 45, SwitchAbandonedDays: 90, ReviewBudgetLines: 400, TrainCadenceMinutes: 1440})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	p.mu.Lock()
	p.ap = &activation.ActivePolicy{Revision: rev, Generation: generation, Policy: pol}
	p.err = nil
	p.mu.Unlock()
}

type contractAt struct{ dir, yaml string }

func testBaseline() contract.Baseline {
	g := func(check string) contract.Gate {
		return contract.Gate{
			Name:      check,
			GateRef:   contract.GateRef{ProducerID: "github-app:1", WorkflowID: "900", WorkflowRevision: "a4ac7e7ccc7544f12d78ba75fd84289a903511f3", CheckID: check},
			Mandatory: true,
		}
	}
	return contract.Baseline{
		Verify: []contract.Gate{g("secret-scan")}, Union: []contract.Gate{g("smoke")},
		Reviewers: []string{"pr-reviewer", "security-reviewer"}, SecurityReviewer: "security-reviewer", PRReviewer: "pr-reviewer",
		Protected:       []string{"CODEOWNERS", ".github/workflows/**"},
		InstallRevision: strings.Repeat("e", 40),
	}
}

// svcContract covers svc/ : src and docs writable, api read-only, locked forbidden, anything else under svc/ not
// writable. Paths outside svc/ are not covered by any contract. It is the topmost contract of its paths: it pins an
// oracle and opens one class of unflagged fixes (INT-17), which the fix tests use.
var svcContract = contractAt{dir: "svc", yaml: "paths:\n  writable: ['src/**', 'docs/**', 'api/**', 'locked/**']\n  readOnly: ['api/**']\n  forbidden: ['locked/**']\n" +
	fixOracleYAML + "fixes:\n  unflagged:\n    - name: rounding\n      boundaries: [http-api, db-write]\n      operations: [update]\n      fields: [total, tax]\n"}

// ---- the rig ----

type rigOpts struct {
	issueTypes bool
	noPolicy   bool
	wrapForge  func(*fake.Forge) intake.Forge
	wrapLoc    func(*fake.Forge) intake.Locator
	wrapReader func(loop.Reader) loop.Reader
	mutCfg     func(*intake.Config)
	mk         storeMaker
	loopCfg    loop.Config
	router     loop.RouterConfig
}

type rig struct {
	t       *testing.T
	clock   *storetest.Clock
	st      store.Store
	fg      *fake.Forge
	repo    forge.RepoID
	repo2   forge.RepoID
	svc     *intake.Service
	pol     *policies
	ref     *refiner
	sw      *scenarioWriter
	pw      *planWriter
	cat     *catalog
	com     *committer
	ho      *holdoutsFake
	logs    *logBuf
	lp      *loop.Loop
	router  *loop.Router
	events  *loop.Events
	denials *audit.Log
	deps    intake.Deps
	cfg     intake.Config
	opts    rigOpts

	deliveries int

	alice, bob, carol, reader, robot forge.Actor
	factory                          forge.Actor
}

func newRig(t *testing.T, mod ...func(*rigOpts)) *rig {
	t.Helper()
	o := rigOpts{mk: memStore}
	for _, m := range mod {
		if m != nil {
			m(&o)
		}
	}
	ctx := t.Context()
	clock := storetest.NewClock()
	now := func() time.Time { return clock.Now().UTC() }
	r := &rig{
		t: t, clock: clock, st: o.mk(t, clock.Now), pol: &policies{}, ref: &refiner{}, opts: o, sw: &scenarioWriter{}, pw: &planWriter{},
		cat: &catalog{}, com: newCommitter(), ho: &holdoutsFake{},
	}
	r.fg = fake.New(now)
	var err error
	if r.repo, err = r.fg.AddRepo(ctx, "app", o.issueTypes); err != nil {
		t.Fatal(err)
	}
	if r.repo2, err = r.fg.AddRepo(ctx, "other", o.issueTypes); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct {
		dst   *forge.Actor
		login string
		kind  forge.ActorKind
		perm  forge.Permission
	}{
		{&r.alice, "alice", forge.ActorUser, forge.PermWrite},
		{&r.bob, "bob", forge.ActorUser, forge.PermWrite},
		{&r.carol, "carol", forge.ActorUser, forge.PermAdmin},
		{&r.reader, "reader", forge.ActorUser, forge.PermRead},
		{&r.robot, "robot", forge.ActorBot, forge.PermWrite},
	} {
		if *a.dst, err = r.fg.AddActor(ctx, a.login, a.kind); err != nil {
			t.Fatal(err)
		}
		for _, repo := range []forge.RepoID{r.repo, r.repo2} {
			if err = r.fg.SetRepoPermission(ctx, repo, a.dst.ID, a.perm); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.factory = r.fg.FactoryActor()
	if !o.noPolicy {
		r.pol.set(t, 1, svcContract)
	}
	buf := &logBuf{}
	r.logs = buf
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.denials, err = audit.New(r.st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	var fg intake.Forge = r.fg
	if o.wrapForge != nil {
		fg = o.wrapForge(r.fg)
	}
	var loc intake.Locator = r.fg
	if o.wrapLoc != nil {
		loc = o.wrapLoc(r.fg)
	}
	r.deps = intake.Deps{
		Forge: fg, Locator: loc, Store: r.st, Policies: r.pol, Refiner: r.ref, Scenarios: r.sw, Specs: r.pw,
		Switches: r.cat, Committer: r.com, Holdouts: r.ho, Denials: r.denials, Now: now, Logger: log,
	}
	r.cfg = intake.Config{
		Forge: forgeName, Authz: authz.Config{Forge: forgeName, InstallID: installation}, FactoryActor: r.factory, BuildVersion: buildVer,
		RefineKeySecret: testRefineSecret, Replans: 2,
	}
	if o.mutCfg != nil {
		o.mutCfg(&r.cfg)
	}
	r.svc, err = intake.New(r.deps, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.wire(r.svc)
	return r
}

// wire (re)builds the router, events and loop around svc.
func (r *rig) wire(svc *intake.Service) {
	r.t.Helper()
	now := func() time.Time { return r.clock.Now().UTC() }
	az, err := authz.New(r.cfg.Authz, noRoles{}, r.denials, now)
	if err != nil {
		r.t.Fatal(err)
	}
	_ = az
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// The router authorizes through the service's own authorizer (built per execution), so its Authz is not used for
	// issue verbs; it needs one for the registered plain verbs only.
	rc := r.opts.router
	rc.Forge = forgeName
	if rc.PerPrincipal == (loop.Limit{}) {
		rc.PerPrincipal = loop.Limit{Burst: 1000, Every: time.Second}
	}
	if rc.PerRepo == (loop.Limit{}) {
		rc.PerRepo = loop.Limit{Burst: 1000, Every: time.Second}
	}
	var reader loop.Reader = r.fg
	if r.opts.wrapReader != nil {
		reader = r.opts.wrapReader(reader)
	}
	r.router, err = loop.NewRouter(loop.RouterDeps{
		Authz: unusedAuthz{}, Reader: reader, Now: now, Logger: log, IssueVerbs: svc.IssueVerbs(),
	}, rc)
	if err != nil {
		r.t.Fatal(err)
	}
	scope, err := loop.NewStaticScope(forgeName, []string{installation}, []string{string(r.repo), string(r.repo2)})
	if err != nil {
		r.t.Fatal(err)
	}
	r.events, err = loop.NewEvents(loop.EventsDeps{Store: r.st, Scope: scope, Reader: reader, Commands: r.router, Logger: log, Issues: svc},
		loop.EventsConfig{Forge: forgeName, InstallationID: installation})
	if err != nil {
		r.t.Fatal(err)
	}
	cfg := r.opts.loopCfg
	if cfg.Owner == "" {
		cfg.Owner = "w1"
	}
	if cfg.Workers == 0 {
		// One worker, so a drain under the rig's frozen clock is deterministic. With several workers, two items of one
		// issue can race on PostgreSQL, and the loser waits out a backoff that the frozen clock never lets elapse. The
		// contention tests race the service directly instead.
		cfg.Workers = 1
	}
	r.lp, err = loop.New(loop.Deps{
		Store: r.st, Now: now, Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Jitter: func() float64 { return 0.5 }, Logger: log, Handlers: r.events.Handlers(),
	}, cfg)
	if err != nil {
		r.t.Fatal(err)
	}
}

type noRoles struct{}

func (noRoles) HasRole(context.Context, authz.Principal, authz.Role, authz.Target) (bool, error) {
	return false, nil
}

// unusedAuthz is the router's authorizer for plain verbs, of which the rig registers none.
type unusedAuthz struct{}

func (unusedAuthz) Authorize(context.Context, authz.Tx, authz.Decision, authz.Target) (authz.Grant, error) {
	return authz.Grant{}, errors.New("the rig registers no plain verb")
}

// ---- driving the loop ----

func (r *rig) enqueue(name string, hint forge.EventHint) {
	r.t.Helper()
	payload, err := json.Marshal(map[string]any{"v": 1, "forge": forgeName, "delivery_id": name, "hint": hint})
	if err != nil {
		r.t.Fatal(err)
	}
	if err = r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		return tx.Enqueue(ctx, store.WorkItem{Key: "delivery/" + forgeName + "/sha256-" + name, Kind: loop.KindForgeEvent, Payload: payload})
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) hintFor(i forge.Issue, action string) forge.EventHint {
	return forge.EventHint{
		Event: "issues", Action: action, InstallationID: installation, RepositoryID: string(i.Repo),
		Subject: forge.EventSubject{ID: strings.TrimPrefix(i.NodeID, "I_"), Number: strconv.Itoa(i.Number)},
	}
}

func (r *rig) name() string {
	r.deliveries++
	return "d" + strconv.Itoa(r.deliveries)
}

// deliver enqueues an issues delivery for the issue and runs the loop until it is idle.
func (r *rig) deliver(i forge.Issue) {
	r.t.Helper()
	r.enqueue(r.name(), r.hintFor(i, "edited"))
	r.drain()
}

// say posts a comment as a person, delivers its webhook and runs the loop.
func (r *rig) say(i forge.Issue, who forge.Actor, body string) forge.Comment {
	r.t.Helper()
	c, err := r.fg.AddComment(r.t.Context(), i.Repo, i.Number, who, body)
	if err != nil {
		r.t.Fatal(err)
	}
	r.deliverComment(c)
	return c
}

func (r *rig) deliverComment(c forge.Comment) {
	r.t.Helper()
	r.enqueue(r.name(), forge.EventHint{
		Event: "issue_comment", Action: "created", InstallationID: installation, RepositoryID: string(c.Repo),
		Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(c.Issue)},
	})
	r.drain()
}

// later lets the loop's backoff pass and runs what became due.
func (r *rig) later() {
	r.t.Helper()
	r.clock.Advance(time.Hour)
	r.drain()
}

// drain steps the loop until nothing is ready.
func (r *rig) drain() {
	r.t.Helper()
	for range 200 {
		n, err := r.lp.Step(r.t.Context())
		if err != nil {
			r.t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
	r.t.Fatal("the loop did not settle")
}

// ---- forge and store helpers ----

func (r *rig) open(author forge.Actor, title, body string) forge.Issue {
	r.t.Helper()
	i, err := r.fg.AddIssue(r.t.Context(), r.repo, author, title, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return i
}

// opened opens an issue and lets the factory see it.
func (r *rig) opened(author forge.Actor, title, body string) forge.Issue {
	r.t.Helper()
	i := r.open(author, title, body)
	r.deliver(i)
	return i
}

func (r *rig) issue(i forge.Issue) forge.Issue {
	r.t.Helper()
	got, err := r.fg.GetIssue(r.t.Context(), i.Repo, i.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

// st is the row's state, decoded loosely for assertions.
type rowState struct {
	V               int    `json:"v"`
	State           string `json:"state"`
	Seq             int    `json:"seq"`
	BindingGen      int    `json:"binding_gen"`
	InputDigest     string `json:"input_digest"`
	TitleBodyDigest string `json:"title_body_digest"`
	RefineRequested string `json:"refine_requested"`
	PolicyGen       int    `json:"policy_generation"`
	Ident           struct {
		Repo            string `json:"repo"`
		Number          int    `json:"number"`
		TransferredFrom string `json:"transferred_from"`
	} `json:"ident"`
	Ideator *struct {
		Forge string `json:"forge"`
		ID    string `json:"id"`
		Login string `json:"login"`
		Basis string `json:"basis"`
	} `json:"ideator"`
	Proposal *struct {
		Seq      int      `json:"seq"`
		Kind     string   `json:"kind"`
		Revision string   `json:"revision"`
		Type     string   `json:"type"`
		Paths    []string `json:"paths"`
		Children []struct {
			Title string `json:"title"`
		} `json:"children"`
	} `json:"proposal"`
	Refusal *struct {
		Seq     int `json:"seq"`
		Reasons []struct {
			Code   string   `json:"code"`
			Paths  []string `json:"paths"`
			Detail string   `json:"detail"`
		} `json:"reasons"`
	} `json:"refusal"`
	Classification *struct {
		Type     string `json:"type"`
		Revision string `json:"revision"`
	} `json:"classification"`
	Split *struct {
		Revision string `json:"revision"`
		Choice   string `json:"choice"`
		Kept     []int  `json:"kept"`
		Children []struct {
			Index  int       `json:"index"`
			Key    string    `json:"key"`
			Status string    `json:"status"`
			SentAt time.Time `json:"sent_at"`
			Number int       `json:"number"`
			NodeID string    `json:"node_id"`
		} `json:"children"`
	} `json:"split"`
	Parent *struct {
		NodeID string `json:"node_id"`
		Number int    `json:"number"`
	} `json:"parent"`
	Receipts []struct {
		Marker string `json:"marker"`
		Body   string `json:"body"`
		Done   bool   `json:"done"`
	} `json:"receipts"`
}

// rowOf returns the issue's store row and its decoded state, or ok=false when there is none.
func (r *rig) rowOf(node string) (store.Row, rowState, bool) {
	r.t.Helper()
	var row store.Row
	var st rowState
	found := true
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindIssue, node)
		if errors.Is(gerr, store.ErrNotFound) {
			found = false
			return nil
		}
		return gerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if !found {
		return row, st, false
	}
	if err = json.Unmarshal(row.Payload, &st); err != nil {
		r.t.Fatal(err)
	}
	return row, st, true
}

func (r *rig) mustRow(i forge.Issue) (store.Row, rowState) {
	r.t.Helper()
	row, st, ok := r.rowOf(i.NodeID)
	if !ok {
		r.t.Fatalf("no row for issue %d", i.Number)
	}
	return row, st
}

func (r *rig) stateOf(i forge.Issue) string {
	r.t.Helper()
	_, st, ok := r.rowOf(i.NodeID)
	if !ok {
		return "(none)"
	}
	return st.State
}

func (r *rig) subject(key store.SubjectKey) (store.Subject, bool) {
	r.t.Helper()
	var s store.Subject
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		s, gerr = tx.GetSubject(ctx, key)
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return s, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return s, true
}

func (r *rig) head(chain string) audit.Head {
	r.t.Helper()
	b := r.st.Decisions()
	if chain == store.ChainDenial {
		b = r.st.Denials()
	}
	l, err := audit.New(b, r.clock.Now)
	if err != nil {
		r.t.Fatal(err)
	}
	h, err := l.Head(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

func (r *rig) entries(chain string) []audit.Entry {
	r.t.Helper()
	b := r.st.Decisions()
	if chain == store.ChainDenial {
		b = r.st.Denials()
	}
	es, err := b.Read(r.t.Context(), 1, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

func (r *rig) denialReasons() []string {
	var out []string
	es := r.entries(store.ChainDenial)
	for k := range es {
		out = append(out, es[k].Attrs["denial_reason"])
	}
	return out
}

// grants counts the granted decisions on the decision chain.
func (r *rig) grants() int {
	n := 0
	es := r.entries(store.ChainDecision)
	for k := range es {
		if e := &es[k]; e.Action == audit.ActionDecision && e.Outcome == string(audit.VerdictGranted) {
			n++
		}
	}
	return n
}

func (r *rig) transitions(node string) []audit.Entry {
	var out []audit.Entry
	es := r.entries(store.ChainDecision)
	for k := range es {
		if e := es[k]; e.Action == audit.ActionStateTransition && e.Subject.ID == node {
			out = append(out, e)
		}
	}
	return out
}

// comments returns the factory's comments on the issue.
func (r *rig) factoryComments(i forge.Issue) []forge.Comment {
	r.t.Helper()
	cs, err := r.fg.ListComments(r.t.Context(), i.Repo, i.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []forge.Comment
	for k := range cs {
		if c := cs[k]; c.Author.ID == r.factory.ID {
			out = append(out, c)
		}
	}
	return out
}

// ---- driving the intake ----

// refineAnswer submits a draft answering the issue's current refinement request.
func (r *rig) key(i forge.Issue) string { return r.ref.last(i.NodeID) }

func ideaDraft(r *rig, i forge.Issue, paths ...string) intake.Draft {
	return intake.Draft{
		NodeID: i.NodeID, RequestKey: r.key(i), Kind: intake.DraftIdea, Summary: "Add the widget", Type: intake.TypeFeature,
		AffectedPaths: paths,
	}
}

// propose submits an idea for the issue and returns its revision.
func (r *rig) propose(i forge.Issue, paths ...string) string {
	r.t.Helper()
	if len(paths) == 0 {
		paths = []string{"svc/src/a.go"}
	}
	rev, err := r.svc.Submit(r.t.Context(), ideaDraft(r, i, paths...))
	if err != nil {
		r.t.Fatalf("Submit: %v", err)
	}
	r.deliver(i) // the factory posts the proposal and labels the issue
	return rev
}

func splitDraft(r *rig, i forge.Issue, titles ...string) intake.Draft {
	d := intake.Draft{
		NodeID: i.NodeID, RequestKey: r.key(i), Kind: intake.DraftSplit, Summary: "Two things", Type: intake.TypeFeature,
	}
	for k, title := range titles {
		d.Children = append(d.Children, intake.ChildDraft{
			Title: title, Summary: "child " + strconv.Itoa(k+1), AffectedPaths: []string{"svc/src/c" + strconv.Itoa(k+1) + ".go"},
		})
	}
	return d
}

func (r *rig) proposeSplit(i forge.Issue, titles ...string) string {
	r.t.Helper()
	rev, err := r.svc.Submit(r.t.Context(), splitDraft(r, i, titles...))
	if err != nil {
		r.t.Fatalf("Submit split: %v", err)
	}
	r.deliver(i)
	return rev
}

func confirmText(rev string) string { return "/lightsout " + intake.VerbConfirm + " " + rev }

func decideText(rev string, kept ...int) string {
	return "/lightsout " + intake.VerbDecide + " " + rev + " " + intake.ChoiceDigest(rev, kept)
}

// settleAll delivers the issue's webhook until no work is left.
func (r *rig) settleAll(i forge.Issue) {
	r.t.Helper()
	for range 3 {
		r.deliver(i)
	}
}

// labels returns the issue's labels, sorted.
func (r *rig) labels(i forge.Issue) []string {
	l := slices.Clone(r.issue(i).Labels)
	slices.Sort(l)
	return l
}

func has(s []string, v string) bool { return slices.Contains(s, v) }

func (r *rig) wantNoDeadLetters() {
	r.t.Helper()
	// A dead-lettered item leaves its subject dirty with no outstanding re-read, which Repair would reschedule.
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		d, derr := tx.DirtySubjects(ctx, store.SubjectKey{}, 100)
		if derr != nil {
			return derr
		}
		if len(d) != 0 {
			return fmt.Errorf("dirty subjects with no re-read: %+v", d)
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func needPG(t *testing.T) string {
	t.Helper()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL intake tests")
	}
	return base
}

// permForge overrides the live permission lookup of the forge the service reads.
type permForge struct {
	intake.Forge
	mu sync.Mutex
	fn func() (forge.Permission, error)
}

func (p *permForge) RepoPermission(ctx context.Context, repo forge.RepoID, actorID string) (forge.Permission, error) {
	p.mu.Lock()
	fn := p.fn
	p.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return p.Forge.RepoPermission(ctx, repo, actorID)
}

func (p *permForge) set(fn func() (forge.Permission, error)) {
	p.mu.Lock()
	p.fn = fn
	p.mu.Unlock()
}

// editUnknown reports the edit state of the listed comments as unknown.
type editUnknown struct {
	loop.Reader
	mu  sync.Mutex
	ids map[string]bool
}

func (e *editUnknown) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	c, err := e.Reader.GetComment(ctx, repo, id)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil && e.ids[id] {
		c.Edit = forge.EditUnknown
	}
	return c, err
}

func (e *editUnknown) mark(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ids == nil {
		e.ids = map[string]bool{}
	}
	e.ids[id] = true
}

// ---- fakes of the plan side ----

// scenarioWriter records scenario requests and is idempotent on the key.
type scenarioWriter struct {
	mu   sync.Mutex
	reqs []intake.ScenarioRequest
	keys map[string]bool
	err  error
}

func (w *scenarioWriter) RequestScenarios(_ context.Context, req intake.ScenarioRequest) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if w.keys == nil {
		w.keys = map[string]bool{}
	}
	if w.keys[req.Key] {
		return nil
	}
	w.keys[req.Key] = true
	w.reqs = append(w.reqs, req)
	return nil
}

func (w *scenarioWriter) calls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.reqs)
}

// callsOfKind counts the requests of the kind.
func (w *scenarioWriter) callsOfKind(kind string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for k := range w.reqs {
		if w.reqs[k].Kind == kind {
			n++
		}
	}
	return n
}

func (w *scenarioWriter) last(node string) (intake.ScenarioRequest, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k := len(w.reqs) - 1; k >= 0; k-- {
		if w.reqs[k].NodeID == node {
			return w.reqs[k], true
		}
	}
	return intake.ScenarioRequest{}, false
}

// planWriter records plan requests and is idempotent on the key.
type planWriter struct {
	mu   sync.Mutex
	reqs []intake.PlanRequest
	keys map[string]bool
	err  error
}

func (w *planWriter) RequestPlan(_ context.Context, req intake.PlanRequest) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if w.keys == nil {
		w.keys = map[string]bool{}
	}
	if w.keys[req.Key] {
		return nil
	}
	w.keys[req.Key] = true
	w.reqs = append(w.reqs, req)
	return nil
}

func (w *planWriter) calls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.reqs)
}

func (w *planWriter) last(node string) (intake.PlanRequest, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k := len(w.reqs) - 1; k >= 0; k-- {
		if w.reqs[k].NodeID == node {
			return w.reqs[k], true
		}
	}
	return intake.PlanRequest{}, false
}

// catalog is the switch catalog: the keys each repository has.
type catalog struct {
	mu   sync.Mutex
	keys map[forge.RepoID][]string
	err  error
}

func (c *catalog) Keys(_ context.Context, repo forge.RepoID) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.keys[repo]), c.err
}

func (c *catalog) add(repo forge.RepoID, keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keys == nil {
		c.keys = map[forge.RepoID][]string{}
	}
	c.keys[repo] = append(c.keys[repo], keys...)
}

// holdoutsFake is the hand-off view of the holdout suite. A test sets the status per issue number.
type holdoutsFake struct {
	mu     sync.Mutex
	status map[holdout.SuiteID]holdout.SuiteStatus
	err    error
	calls  int
	// inner, when set, answers Status in place of the per-suite statuses.
	inner intake.Holdouts
	// after, when set, runs after the n-th call returned its answer.
	hook func(n int)
}

func (h *holdoutsFake) Status(ctx context.Context, id holdout.SuiteID) (holdout.SuiteStatus, error) {
	h.mu.Lock()
	h.calls++
	n, hook, err, inner := h.calls, h.hook, h.err, h.inner
	st := h.status[id]
	h.mu.Unlock()
	if hook != nil {
		defer hook(n)
	}
	if inner != nil {
		return inner.Status(ctx, id) //nolint:wrapcheck // a test fake passes the inner view's answer through
	}
	return st, err
}

func (h *holdoutsFake) set(id holdout.SuiteID, st holdout.SuiteStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.status == nil {
		h.status = map[holdout.SuiteID]holdout.SuiteStatus{}
	}
	h.status[id] = st
}

// committer is the fake spec committer: it records each write per ref, is idempotent on the key, can pause through a
// hook and can crash after it accepted a write and before it returns.
type committer struct {
	mu     sync.Mutex
	writes map[string][]intake.SpecCommit // by ref
	byKey  map[string]intake.SpecRef
	n      int
	// before runs at the start of a call (outside the lock): a test pauses or changes the world there.
	before func(c intake.SpecCommit)
	// crashAfter, when set, makes the next accepted write fail after it was accepted.
	crashAfter bool
}

func newCommitter() *committer {
	return &committer{writes: map[string][]intake.SpecCommit{}, byKey: map[string]intake.SpecRef{}}
}

var errCrash = errors.New("committer crashed after the write")

func (c *committer) CommitSpec(_ context.Context, in intake.SpecCommit) (intake.SpecRef, error) {
	c.mu.Lock()
	before := c.before
	c.mu.Unlock()
	if before != nil {
		before(in)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ref, ok := c.byKey[in.Key]
	if !ok {
		c.n++
		ref = intake.SpecRef{Ref: specRefOf(in), SHA: fmt.Sprintf("%040x", c.n)}
		c.byKey[in.Key] = ref
		c.writes[ref.Ref] = append(c.writes[ref.Ref], in)
	}
	if c.crashAfter {
		c.crashAfter = false
		return intake.SpecRef{}, errCrash
	}
	return ref, nil
}

func (c *committer) refWrites(ref string) []intake.SpecCommit {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.writes[ref])
}

func (c *committer) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func specRefOf(c intake.SpecCommit) string { return specplan.SpecRef(c.SwitchKey, c.PlanRevision) }

// confirmedState reports whether a feature that was just confirmed is in the state a re-read may or may not have moved
// on from: classified, or already asking for scenarios.
func confirmedState(s string) bool { return s == "classified" || s == "scenarios" }
