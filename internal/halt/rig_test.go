// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt_test

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

const (
	installID    = "halt-inst-7" // not the fixture's "inst-1"
	hintInstall  = "gh-inst-9"   // the installation the webhook hints name
	installRev1  = "1111111111111111111111111111111111111111"
	installRev2  = "2222222222222222222222222222222222222222"
	fixturePath  = "../install/testdata/valid.yaml"
	fixtureForge = "installation: { id: \"inst-1\", forge: github }"
)

// storeMaker makes a store whose time comes from clock.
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

func needPG(t *testing.T) string {
	t.Helper()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL halt tests")
	}
	return base
}

// openPG creates a database of its own, migrates it and opens a store on it.
func openPG(t *testing.T, base string, clock func() time.Time) (st store.Store, dbURL string) {
	t.Helper()
	var b [6]byte
	if _, err := crand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_h_" + hex.EncodeToString(b[:])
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
	st, err = pgstore.Open(t.Context(), pgstore.Config{
		URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler), MaxConns: 8, ReservedConns: 1, HoldoutConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, u.String()
}

// installConfig is the install fixture with its own install ID, forge, admins and control issue.
func installConfig(t *testing.T, revision string, admins []string, ctlRepo string, ctlNumber int) *install.Config {
	t.Helper()
	return installConfigFor(t, installID, revision, admins, ctlRepo, ctlNumber)
}

// installConfigFor is installConfig for another install ID.
func installConfigFor(t *testing.T, id, revision string, admins []string, ctlRepo string, ctlNumber int) *install.Config {
	t.Helper()
	section := "halt: { controlIssue: { repo: \"" + ctlRepo + "\", number: " + strconv.Itoa(ctlNumber) + " } }\ncontractDefaults:"
	return fixtureConfig(t, id, revision, admins, section)
}

// installConfigNoHalt is the install config of the rig's install ID without a halt section.
func installConfigNoHalt(t *testing.T, admins []string) *install.Config {
	t.Helper()
	return fixtureConfig(t, installID, installRev1, admins, "contractDefaults:")
}

func fixtureConfig(t *testing.T, id, revision string, admins []string, contractDefaults string) *install.Config {
	t.Helper()
	data, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	var list strings.Builder
	for _, a := range admins {
		list.WriteString("  - { forge: fake, id: \"" + a + "\" }\n")
	}
	for _, r := range [][2]string{
		{fixtureForge, "installation: { id: \"" + id + "\", forge: fake }"},
		{"members: [{ forge: github, id: \"111\" }, { forge: github, id: \"222\" }]", "members: [{ forge: fake, id: \"111\" }, { forge: fake, id: \"222\" }]"},
		{"admins:\n  - { forge: github, id: \"12345\" }\n", "admins:\n" + list.String()},
		{"github:team:9876", "fake:team:9876"},
		{"contractDefaults:", contractDefaults},
	} {
		if strings.Count(doc, r[0]) != 1 {
			t.Fatalf("the install fixture changed: %q occurs %d times", r[0], strings.Count(doc, r[0]))
		}
		doc = strings.Replace(doc, r[0], r[1], 1)
	}
	cfg, err := install.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse install fixture: %v", err)
	}
	cfg, err = cfg.WithRevision(revision)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// source is a switchable InstallSource.
type source struct {
	mu  sync.Mutex
	cfg *install.Config
	err error
}

func (s *source) Current(context.Context) (*install.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, s.err
}

func (s *source) set(cfg *install.Config, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.err = cfg, err
}

// fencer is a recording halt.Fencer.
type fencer struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fencer) Fence(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.err
}

func (f *fencer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// forgeSpy counts forge calls and can fail or hang them.
type forgeSpy struct {
	fg *fake.Forge
	mu sync.Mutex
	// gets and posts count GetComment and CreateComment calls.
	gets, posts int
	getErr      error
	postErr     error
	// afterPost runs after a successful CreateComment, to move the state between the post and its record.
	afterPost func()
	// block, if set, is waited on by GetComment after it signals entered.
	block   chan struct{}
	entered chan struct{}
}

func (s *forgeSpy) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	s.mu.Lock()
	s.gets++
	err, block, entered := s.getErr, s.block, s.entered
	s.mu.Unlock()
	if block != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-block:
		case <-ctx.Done():
			return forge.Comment{}, ctx.Err()
		}
	}
	if err != nil {
		return forge.Comment{}, err
	}
	return s.fg.GetComment(ctx, repo, id)
}

func (s *forgeSpy) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	s.mu.Lock()
	s.posts++
	err := s.postErr
	s.mu.Unlock()
	if err != nil {
		return forge.Comment{}, err
	}
	c, err := s.fg.CreateComment(ctx, repo, issue, body)
	s.mu.Lock()
	hook := s.afterPost
	s.mu.Unlock()
	if hook != nil && err == nil {
		hook()
	}
	return c, err
}

func (s *forgeSpy) calls() (gets, posts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets, s.posts
}

func (s *forgeSpy) set(fn func(*forgeSpy)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// logBuf is a goroutine-safe log sink.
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

// noRoles is the router's own authorizer's role source: it holds no role. The halt verbs never use it.
type noRoles struct{}

func (noRoles) HasRole(context.Context, authz.Principal, authz.Role, authz.Target) (bool, error) {
	return false, nil
}

// rig is the halt service on the real router, events and loop, over a forge fake.
type rig struct {
	t     *testing.T
	clock *storetest.Clock
	st    store.Store
	// pgURL is the URL of the rig's own database, set for a PostgreSQL rig.
	pgURL string
	fg    *fake.Forge
	spy   *forgeSpy
	src   *source
	fence *fencer
	logs  *logBuf
	svc   *halt.Service
	gate  *halt.Gate
	lp    *loop.Loop
	// ctlRepo and appRepo are the repositories; ctl is the control issue, app an issue in appRepo.
	ctlRepo, appRepo forge.RepoID
	ctl, app         forge.Issue
	// adminA, adminB and adminC are install admins (which of them depends on the config), nobody has no role.
	adminA, adminB, adminC, nobody forge.Actor
	// reread is the issue re-reader the events call, when withIssues is set.
	reread *rereader
}

// rereader is a loop.IssueRereader that records its calls.
type rereader struct {
	mu    sync.Mutex
	calls []int
}

func (r *rereader) RereadIssue(_ context.Context, _ forge.RepoID, number int) (func(context.Context, store.Txn) error, error) {
	r.mu.Lock()
	r.calls = append(r.calls, number)
	r.mu.Unlock()
	return func(context.Context, store.Txn) error { return nil }, nil
}

func (r *rereader) numbers() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.calls...)
}

type rigOpts struct {
	rereads bool
	// repoBurst, if set, is the router's per-repository burst, refilled once an hour.
	repoBurst int
	// denialWrap, if set, wraps the backend of the denial chain.
	denialWrap func(audit.Backend) audit.Backend
}

// newRig builds a rig whose install config (revision 1) lists adminA and adminB.
func newRig(t *testing.T, mk storeMaker, mod ...func(*rigOpts)) *rig {
	t.Helper()
	var o rigOpts
	for _, m := range mod {
		m(&o)
	}
	clock := storetest.NewClock()
	now := func() time.Time { return clock.Now().UTC() }
	r := &rig{t: t, clock: clock, st: mk(t, clock.Now), fg: fake.New(now), fence: &fencer{}, logs: &logBuf{}}
	var err error
	if r.ctlRepo, err = r.fg.AddRepo(t.Context(), "ops", false); err != nil {
		t.Fatal(err)
	}
	if r.appRepo, err = r.fg.AddRepo(t.Context(), "app", false); err != nil {
		t.Fatal(err)
	}
	for name, dst := range map[string]*forge.Actor{"admin-a": &r.adminA, "admin-b": &r.adminB, "admin-c": &r.adminC, "nobody": &r.nobody} {
		if *dst, err = r.fg.AddActor(t.Context(), name, forge.ActorUser); err != nil {
			t.Fatal(err)
		}
	}
	if r.ctl, err = r.fg.AddIssue(t.Context(), r.ctlRepo, r.nobody, "control", "halt and resume here"); err != nil {
		t.Fatal(err)
	}
	if r.app, err = r.fg.AddIssue(t.Context(), r.appRepo, r.nobody, "app", "body"); err != nil {
		t.Fatal(err)
	}
	r.src = &source{cfg: r.config(installRev1, r.adminA, r.adminB)}
	r.spy = &forgeSpy{fg: r.fg}
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	denialBackend := r.st.Denials()
	if o.denialWrap != nil {
		denialBackend = o.denialWrap(denialBackend)
	}
	denials, err := audit.New(denialBackend, now)
	if err != nil {
		t.Fatal(err)
	}
	r.gate = halt.NewGate(r.st, installID)
	r.svc, err = halt.New(halt.Deps{
		Gate: r.gate, Store: r.st, Install: r.src, Denials: denials, Comments: r.spy, Poster: r.spy,
		Fencers: []halt.Fencer{r.fence}, Now: now, Rand: rand.NewChaCha8([32]byte{7}), Logger: log,
	}, halt.Config{InstallID: installID, Forge: fake.ForgeName, FactoryActorID: r.fg.FactoryActor().ID})
	if err != nil {
		t.Fatal(err)
	}
	routerAuthz, err := authz.New(authz.Config{Forge: fake.ForgeName, InstallID: installID}, noRoles{}, denials, now)
	if err != nil {
		t.Fatal(err)
	}
	repoLimit := loop.Limit{Burst: 1000, Every: time.Second}
	if o.repoBurst > 0 {
		repoLimit = loop.Limit{Burst: o.repoBurst, Every: time.Hour}
	}
	router, err := loop.NewRouter(loop.RouterDeps{
		Authz: routerAuthz, Reader: r.fg, Now: now, Logger: log, IssueVerbs: r.svc.Verbs(), Fence: r.gate,
	}, loop.RouterConfig{Forge: fake.ForgeName, PerPrincipal: loop.Limit{Burst: 1000, Every: time.Second}, PerRepo: repoLimit})
	if err != nil {
		t.Fatal(err)
	}
	scope, err := loop.NewStaticScope(fake.ForgeName, []string{hintInstall}, []string{string(r.ctlRepo), string(r.appRepo)})
	if err != nil {
		t.Fatal(err)
	}
	ed := loop.EventsDeps{Store: r.st, Scope: scope, Reader: r.fg, Commands: router, Logger: log, Fence: r.gate}
	if o.rereads {
		r.reread = &rereader{}
		ed.Issues = r.reread
	}
	events, err := loop.NewEvents(ed, loop.EventsConfig{Forge: fake.ForgeName, InstallationID: hintInstall})
	if err != nil {
		t.Fatal(err)
	}
	r.lp, err = loop.New(loop.Deps{
		Store: r.st, Now: now, Logger: log, Handlers: events.Handlers(),
		Sleep:  func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Jitter: func() float64 { return 0.5 },
	}, loop.Config{Owner: "w1", MaxAttempts: 4, BackoffBase: time.Second, BackoffMax: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	return r
}

// config is an install config at revision with the given admins and the rig's control issue.
func (r *rig) config(revision string, admins ...forge.Actor) *install.Config {
	r.t.Helper()
	ids := make([]string, len(admins))
	for i, a := range admins {
		ids[i] = a.ID
	}
	return installConfig(r.t, revision, ids, string(r.ctlRepo), r.ctl.Number)
}

// state is the current halt state and revision.
func (r *rig) state() (halt.State, string) {
	r.t.Helper()
	var s halt.State
	var row store.Row
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var err error
		s, row, err = halt.Load(ctx, tx, installID)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return s, row.CurrentRevision
}

// say posts a comment as author on the issue.
func (r *rig) say(author forge.Actor, repo forge.RepoID, number int, body string) forge.Comment {
	r.t.Helper()
	c, err := r.fg.AddComment(r.t.Context(), repo, number, author, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// sayOnControl posts a comment as author on the control issue.
func (r *rig) sayOnControl(author forge.Actor, body string) forge.Comment {
	r.t.Helper()
	return r.say(author, r.ctlRepo, r.ctl.Number, body)
}

// deliver enqueues what webhook ingest would for the comment, named by name.
func (r *rig) deliver(name string, c forge.Comment) {
	r.t.Helper()
	r.deliverHint(name, forge.EventHint{
		Event: "issue_comment", Action: "created", InstallationID: hintInstall, RepositoryID: string(c.Repo),
		Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(c.Issue)},
	})
}

func (r *rig) deliverHint(name string, h forge.EventHint) {
	r.t.Helper()
	payload := `{"v":1,"forge":"` + fake.ForgeName + `","delivery_id":"` + name + `","hint":` + mustJSON(r.t, h) + `}`
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		return tx.Enqueue(ctx, store.WorkItem{Key: "delivery/" + fake.ForgeName + "/sha256-" + name, Kind: loop.KindForgeEvent, Payload: []byte(payload)})
	}); err != nil {
		r.t.Fatal(err)
	}
}

// drain steps the loop until nothing is ready.
func (r *rig) drain() {
	r.t.Helper()
	for range 100 {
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

// command posts "/lightsout <verb> <revision>" on the control issue as author, delivers it and runs the loop.
func (r *rig) command(author forge.Actor, verb, revision string) forge.Comment {
	r.t.Helper()
	c := r.sayOnControl(author, "/lightsout "+verb+" "+revision)
	r.deliver("d-"+c.ID, c)
	r.drain()
	return c
}

// grants are the granted entries of the decision chain.
func (r *rig) grants() []audit.Entry {
	r.t.Helper()
	es, err := r.st.Decisions().Read(r.t.Context(), 1, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

// denials are the entries of the denial chain.
func (r *rig) denials() []audit.Entry {
	r.t.Helper()
	es, err := r.st.Denials().Read(r.t.Context(), 1, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

// wantDenial checks that the denial chain holds a new entry since before, with the reason and the decision ID of c.
func (r *rig) wantDenial(before int, c forge.Comment, reason authz.Reason) {
	r.t.Helper()
	es := r.denials()
	if len(es) != before+1 {
		r.t.Fatalf("denials = %d entries, want %d (one new)", len(es), before+1)
	}
	e := es[len(es)-1]
	if got := e.Attrs["denial_reason"]; got != string(reason) {
		r.t.Errorf("denial reason = %q, want %q", got, reason)
	}
	if got, want := e.Attrs["decision_id"], fake.ForgeName+":issue-comment:"+c.ID; got != want {
		r.t.Errorf("denial decision = %q, want %q", got, want)
	}
}

// wantState checks the halt state.
func (r *rig) wantState(halted bool, generation uint64) {
	r.t.Helper()
	s, _ := r.state()
	if s.Halted != halted || s.Generation != generation {
		r.t.Fatalf("halt state = halted %v, generation %d; want halted %v, generation %d", s.Halted, s.Generation, halted, generation)
	}
}

// consume marks a decision ID as used, as a committed earlier use would.
func (r *rig) consume(id string) {
	r.t.Helper()
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error { return tx.Consume(ctx, id) }); err != nil && !errors.Is(err, authz.ErrReplayed) {
		r.t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newClockFunc returns the clock of a store that has no rig.
func newClockFunc() func() time.Time { return storetest.NewClock().Now }
