// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

const (
	forgeName    = "fake"
	installation = "inst-1"
)

// storeMaker makes a store whose time comes from clock.
type storeMaker func(t *testing.T, clock func() time.Time) store.Store

// forEachStore runs fn against memstore always and pgstore when LIGHTSOUT_TEST_POSTGRES_URL is set.
func forEachStore(t *testing.T, fn func(t *testing.T, mk storeMaker)) {
	t.Helper()
	t.Run("mem", func(t *testing.T) {
		t.Parallel()
		fn(t, func(t *testing.T, clock func() time.Time) store.Store {
			t.Helper()
			st, err := memstore.New(clock)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			return st
		})
	})
	t.Run("pg", func(t *testing.T) {
		t.Parallel()
		base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
		if base == "" {
			t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL loop tests")
		}
		fn(t, func(t *testing.T, clock func() time.Time) store.Store {
			t.Helper()
			return openPG(t, base, clock)
		})
	})
}

// openPG creates a database of its own, migrates it and opens a store on it. The database is dropped by name when
// the test ends; nothing else on the server is touched.
func openPG(t *testing.T, base string, clock func() time.Time) store.Store {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_l_" + hex.EncodeToString(b[:])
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
	st, err := pgstore.Open(t.Context(), pgstore.Config{URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler), MaxConns: 4, ReservedConns: 1, HoldoutConns: 1})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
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

func newLogger() (*slog.Logger, *logBuf) {
	buf := &logBuf{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// sleeper is a fake Sleep that never sleeps: it records the request and returns when the test wakes it or ctx ends.
type sleeper struct {
	mu    sync.Mutex
	calls []time.Duration
	wake  chan struct{}
	asked chan struct{}
}

func newSleeper() *sleeper {
	return &sleeper{wake: make(chan struct{}, 1024), asked: make(chan struct{}, 1024)}
}

func (s *sleeper) Sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.calls = append(s.calls, d)
	s.mu.Unlock()
	select {
	case s.asked <- struct{}{}:
	default:
	}
	select {
	case <-s.wake:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// jitter is a settable jitter source.
type jitter struct {
	mu sync.Mutex
	v  float64
}

func (j *jitter) Next() float64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.v
}

func (j *jitter) set(v float64) {
	j.mu.Lock()
	j.v = v
	j.mu.Unlock()
}

// utc is the clock the loop sees: the store clock, in UTC.
func utc(c *storetest.Clock) func() time.Time { return func() time.Time { return c.Now().UTC() } }

// enqueue puts a work item on the queue.
func enqueue(t *testing.T, st store.Store, w store.WorkItem) {
	t.Helper()
	if err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error { return tx.Enqueue(ctx, w) }); err != nil {
		t.Fatal(err)
	}
}

// rig is a loop wired to the forge fake, with a router and one registered verb.
type rig struct {
	t      *testing.T
	clock  *storetest.Clock
	st     store.Store
	fg     *fake.Forge
	repo   forge.RepoID
	issue  forge.Issue
	repo2  forge.RepoID // the second repository, with o.second
	issue2 forge.Issue
	alice  forge.Actor
	bob    forge.Actor
	scope  *loop.StaticScope
	roles  *roles
	logs   *logBuf
	jit    *jitter
	sleep  *sleeper
	events *loop.Events
	router *loop.Router
	lp     *loop.Loop
	rev    string
	// wrapAuthz, if set, wraps the real authorizer (for tests that act between Authorize and the write).
	wrapAuthz func(loop.Authorizer) loop.Authorizer
	deadMu    sync.Mutex
	dead      map[string]string
	// onApply runs inside the verb's Apply, after the grant.
	onApply func()
}

// roles is a RoleSource: only ideators hold the ideator role, and err fails every lookup.
type roles struct {
	mu       sync.Mutex
	ideators map[string]bool
	err      error
	calls    int
}

func (r *roles) HasRole(_ context.Context, p authz.Principal, role authz.Role, _ authz.Target) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.err != nil {
		return false, r.err
	}
	return role == authz.RoleIdeator && r.ideators[p.ID], nil
}

func (r *roles) setErr(err error) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
}

func (r *roles) lookups() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type rigOpts struct {
	router   loop.RouterConfig
	cfg      loop.Config
	reader   func(loop.Reader) loop.Reader
	handlers func(map[string]loop.Handler)
	noVerbs  bool
	verbs    []loop.Verb // replaces the default verb when set
	changes  []loop.ChangeVerb
	issues   loop.IssueRereader  // enables the issue re-read
	verify   loop.VerifyRereader // enables the pull request and repository re-reads
	accept   loop.AcceptanceRereader
	union    loop.TrainRereader
	iverbs   []loop.IssueVerb
	second   bool // a second repository, with an issue, that is also in scope
	fence    loop.Fence
	recheck  time.Duration                 // the fence recheck of the router and the events
	refusal  int                           // the events' RefusalRepairPasses; 0 keeps the default
	wrap     func(store.Store) store.Store // wraps the store the events and the loop use
}

func newRig(t *testing.T, mk storeMaker, mod func(*rigOpts)) *rig {
	t.Helper()
	o := rigOpts{router: loop.RouterConfig{PerPrincipal: loop.Limit{Burst: 100, Every: time.Second}, PerRepo: loop.Limit{Burst: 100, Every: time.Second}}}
	if mod != nil {
		mod(&o)
	}
	clock := storetest.NewClock()
	now := utc(clock)
	r := &rig{t: t, clock: clock, st: mk(t, clock.Now), jit: &jitter{}, sleep: newSleeper(), rev: storetest.Rev(1)}
	log, buf := newLogger()
	r.logs = buf
	r.fg = fake.New(now)
	var err error
	if r.repo, err = r.fg.AddRepo(t.Context(), "app", false); err != nil {
		t.Fatal(err)
	}
	if r.alice, err = r.fg.AddActor(t.Context(), "alice", forge.ActorUser); err != nil {
		t.Fatal(err)
	}
	if r.bob, err = r.fg.AddActor(t.Context(), "bob", forge.ActorUser); err != nil {
		t.Fatal(err)
	}
	if r.issue, err = r.fg.AddIssue(t.Context(), r.repo, r.alice, "idea", "body"); err != nil {
		t.Fatal(err)
	}
	repos := []string{string(r.repo)}
	if o.second {
		if r.repo2, err = r.fg.AddRepo(t.Context(), "app2", false); err != nil {
			t.Fatal(err)
		}
		if r.issue2, err = r.fg.AddIssue(t.Context(), r.repo2, r.alice, "idea2", "body"); err != nil {
			t.Fatal(err)
		}
		repos = append(repos, string(r.repo2))
	}
	r.scope, err = loop.NewStaticScope(forgeName, []string{installation}, repos)
	if err != nil {
		t.Fatal(err)
	}
	r.roles = &roles{ideators: map[string]bool{r.alice.ID: true}}
	denials, err := audit.New(r.st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	az, err := authz.New(authz.Config{Forge: forgeName, InstallID: installation}, r.roles, denials, now)
	if err != nil {
		t.Fatal(err)
	}
	var reader loop.Reader = r.fg
	if o.reader != nil {
		reader = o.reader(reader)
	}
	verbs := []loop.Verb{{
		Name: "approve", Operation: authz.OpConfirmClassification,
		Apply: func(_ context.Context, row store.Row, g authz.Grant) (store.Row, error) {
			if r.onApply != nil {
				r.onApply()
			}
			row.Payload = json.RawMessage(`{"state":"confirmed"}`)
			row.ApprovedRevision = g.Target.Revision
			return row, nil
		},
	}}
	if o.noVerbs {
		verbs = nil
	}
	if o.verbs != nil {
		verbs = o.verbs
	}
	r.router, err = loop.NewRouter(loop.RouterDeps{
		Authz: indirectAuthz{r: r, real: az}, Reader: reader, Now: now, Logger: log, Verbs: verbs, ChangeVerbs: o.changes, IssueVerbs: o.iverbs, Fence: o.fence,
	}, withForge(o.router, o.recheck))
	if err != nil {
		t.Fatal(err)
	}
	loopStore := r.st
	if o.wrap != nil {
		loopStore = o.wrap(r.st)
	}
	r.events, err = loop.NewEvents(loop.EventsDeps{Store: loopStore, Scope: r.scope, Reader: reader, Commands: r.router, Logger: log, Issues: o.issues, Verify: o.verify, Acceptance: o.accept, Union: o.union, Fence: o.fence},
		loop.EventsConfig{Forge: forgeName, InstallationID: installation, FenceRecheck: o.recheck, RefusalRepairPasses: o.refusal})
	if err != nil {
		t.Fatal(err)
	}
	handlers := r.events.Handlers()
	if o.handlers != nil {
		o.handlers(handlers)
	}
	// Record every dead letter (key -> reason), so a test can tell a completed item from a dead-lettered one.
	r.dead = map[string]string{}
	for kind, h := range handlers {
		orig := h.Dead
		h.Dead = func(ctx context.Context, tx store.Txn, it store.WorkItem, reason string, cause error) error {
			r.deadMu.Lock()
			r.dead[it.Key] = reason
			r.deadMu.Unlock()
			if orig != nil {
				return orig(ctx, tx, it, reason, cause)
			}
			return nil
		}
		handlers[kind] = h
	}
	cfg := o.cfg
	if cfg.Owner == "" {
		cfg.Owner = "w1"
	}
	r.lp, err = loop.New(loop.Deps{Store: loopStore, Now: now, Sleep: r.sleep.Sleep, Jitter: r.jit.Next, Logger: log, Handlers: handlers}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func withForge(c loop.RouterConfig, recheck time.Duration) loop.RouterConfig {
	c.Forge = forgeName
	c.FenceRecheck = recheck
	return c
}

// indirectAuthz lets a test wrap the real authorizer after the rig is built.
type indirectAuthz struct {
	r    *rig
	real loop.Authorizer
}

func (i indirectAuthz) Authorize(ctx context.Context, tx authz.Tx, d authz.Decision, tg authz.Target) (authz.Grant, error) {
	if i.r.wrapAuthz != nil {
		return i.r.wrapAuthz(i.real).Authorize(ctx, tx, d, tg)
	}
	return i.real.Authorize(ctx, tx, d, tg)
}

// deadLetters returns the work keys that were dead-lettered, with their reason codes.
func (r *rig) deadLetters() map[string]string {
	r.deadMu.Lock()
	defer r.deadMu.Unlock()
	out := map[string]string{}
	for k, v := range r.dead {
		out[k] = v
	}
	return out
}

// seedRow stores the issue's state row at the rig's revision.
func (r *rig) seedRow() {
	r.t.Helper()
	row := store.Row{
		Kind: store.KindIssue, ID: r.issue.NodeID, Repo: string(r.repo), CurrentRevision: r.rev, SchemaVersion: 1,
		Payload: json.RawMessage(`{"state":"new"}`),
	}
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, row, 0, "")
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) row() store.Row {
	r.t.Helper()
	var row store.Row
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var err error
		row, err = tx.Get(ctx, store.KindIssue, r.issue.NodeID)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return row
}

// state returns the issue row's payload "state".
func (r *rig) state() string {
	r.t.Helper()
	var p struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(r.row().Payload, &p); err != nil {
		r.t.Fatal(err)
	}
	return p.State
}

func (r *rig) subject(commentID string) store.Subject {
	r.t.Helper()
	var s store.Subject
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var err error
		s, err = tx.GetSubject(ctx, r.key(commentID))
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *rig) key(commentID string) store.SubjectKey {
	return store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "comment", ID: commentID}
}

func (r *rig) comment(author forge.Actor, body string) forge.Comment {
	r.t.Helper()
	c, err := r.fg.AddComment(r.t.Context(), r.repo, r.issue.Number, author, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// approve is the command text approving the rig's current revision.
func (r *rig) approve() string { return "/lightsout approve " + r.rev }

// deliver enqueues what webhook ingest would for an issue_comment delivery, named by name.
func (r *rig) deliver(name string, c forge.Comment) {
	r.t.Helper()
	r.deliverHint(name, forge.EventHint{
		Event: "issue_comment", Action: "created", InstallationID: installation, RepositoryID: string(r.repo),
		Subject: forge.EventSubject{ID: c.ID, Number: "1"},
	})
}

func (r *rig) deliverHint(name string, h forge.EventHint) {
	r.t.Helper()
	payload, err := json.Marshal(map[string]any{"v": 1, "forge": forgeName, "delivery_id": name, "hint": h})
	if err != nil {
		r.t.Fatal(err)
	}
	enqueue(r.t, r.st, store.WorkItem{Key: "delivery/" + forgeName + "/sha256-" + name, Kind: "forge-event", Payload: payload})
}

// drain steps the loop until nothing is ready, and returns how many items it ran.
func (r *rig) drain() int {
	r.t.Helper()
	total := 0
	for range 50 {
		n, err := r.lp.Step(r.t.Context())
		if err != nil {
			r.t.Fatal(err)
		}
		if n == 0 {
			return total
		}
		total += n
	}
	r.t.Fatal("the loop did not settle")
	return total
}

func (r *rig) decisionHead() audit.Head {
	r.t.Helper()
	l, err := audit.New(r.st.Decisions(), r.clock.Now)
	if err != nil {
		r.t.Fatal(err)
	}
	h, err := l.Head(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

func (r *rig) denialHead() audit.Head {
	r.t.Helper()
	l, err := audit.New(r.st.Denials(), r.clock.Now)
	if err != nil {
		r.t.Fatal(err)
	}
	h, err := l.Head(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

func (r *rig) denialReasons() []string {
	r.t.Helper()
	es, err := r.st.Denials().Read(r.t.Context(), 1, 100)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for i := range es {
		out = append(out, es[i].Attrs["denial_reason"])
	}
	return out
}

// consumable reports whether id can still be consumed (and rolls that back).
func (r *rig) consumable(id string) bool {
	r.t.Helper()
	errStop := errors.New("roll back")
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		if cerr := tx.Consume(ctx, id); cerr != nil {
			return cerr
		}
		return errStop // roll back
	})
	return errors.Is(err, errStop)
}

func has(s []string, v string) bool { return slices.Contains(s, v) }
