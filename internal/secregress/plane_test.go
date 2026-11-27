// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package secregress_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// ownersFile is the CODEOWNERS of the app repository's main: carol owns everything, and /svc/ is also listed for
// "readonly", who holds only read access and so owns nothing as far as GitHub's rule goes.
const ownersFile = "* @carol\n/svc/ @readonly @carol\n"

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

// fencer is a recording halt.Fencer.
type fencer struct {
	mu    sync.Mutex
	calls int
}

func (f *fencer) Fence(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return nil
}

// noRoles is the router's own authorizer's role source: it holds no role. The halt verbs never use it.
type noRoles struct{}

func (noRoles) HasRole(context.Context, authz.Principal, authz.Role, authz.Target) (bool, error) {
	return false, nil
}

// plane is the control plane under test: the fake forge as the forge, the real store, audit logs, event loop, router,
// authorizer, CODEOWNERS role source, halt service and install config.
type plane struct {
	t     *testing.T
	clock *storetest.Clock
	st    store.Store
	fg    *fake.Forge
	src   *installSource
	fence *fencer
	logs  *logBuf
	svc   *halt.Service
	gate  *halt.Gate
	v     *verify.Verifier
	lp    *loop.Loop

	opsRepo, appRepo, otherRepo forge.RepoID
	ctl                         forge.Issue
	// adminA and adminB are install admins at install revision 1. carol and dave hold write on app and only carol is
	// in CODEOWNERS. readonly holds read access and is listed in CODEOWNERS for /svc/. nobody has no role anywhere.
	adminA, adminB, carol, dave, readonly, nobody forge.Actor
	bot                                           forge.Actor

	mainTree map[string]string
	// trees are the whole trees of the pull requests' heads, by number.
	trees    map[int]map[string]string
	branches int
}

// pullRequest is a pull request on the app repository with the node ID of its issue view.
type pullRequest struct {
	forge.PullRequest
	Node string
	// Files are the files the pull request adds or changes on top of main.
	Files map[string]string
}

// newPlane builds the plane over a store from mk.
func newPlane(t *testing.T, mk storeMaker, opts ...planOpt) *plane {
	t.Helper()
	var o planOptions
	for _, opt := range opts {
		opt(&o)
	}
	ctx := t.Context()
	clock := storetest.NewClock()
	now := func() time.Time { return clock.Now().UTC() }
	p := &plane{t: t, clock: clock, st: mk(t, clock.Now), fg: fake.New(now), fence: &fencer{}, logs: &logBuf{}}
	var err error
	// A fixed order, so the fake IDs are the same on every run.
	for _, r := range []struct {
		name string
		dst  *forge.RepoID
	}{{"ops", &p.opsRepo}, {"app", &p.appRepo}, {"other", &p.otherRepo}} {
		if *r.dst, err = p.fg.AddRepo(ctx, r.name, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []struct {
		name string
		dst  *forge.Actor
	}{
		{"admin-a", &p.adminA}, {"admin-b", &p.adminB}, {"carol", &p.carol}, {"dave", &p.dave}, {"readonly", &p.readonly}, {"nobody", &p.nobody},
	} {
		if *a.dst, err = p.fg.AddActor(ctx, a.name, forge.ActorUser); err != nil {
			t.Fatal(err)
		}
	}
	if p.bot, err = p.fg.AddActor(ctx, "ci-bot", forge.ActorBot); err != nil {
		t.Fatal(err)
	}
	for actor, perm := range map[string]forge.Permission{p.carol.ID: forge.PermWrite, p.dave.ID: forge.PermWrite, p.readonly.ID: forge.PermRead} {
		if err = p.fg.SetRepoPermission(ctx, p.appRepo, actor, perm); err != nil {
			t.Fatal(err)
		}
	}
	if p.ctl, err = p.fg.AddIssue(ctx, p.opsRepo, p.nobody, "control", "halt and resume here"); err != nil {
		t.Fatal(err)
	}
	p.trees = map[int]map[string]string{}
	p.mainTree = p.treeWith(ownersFile)
	p.setMain(p.mainTree)

	p.src = &installSource{cfg: p.config(installRev1, p.adminA, p.adminB)}
	log := slog.New(slog.NewJSONHandler(p.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	denials, err := audit.New(p.st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	p.gate = halt.NewGate(p.st, installID)
	p.svc, err = halt.New(halt.Deps{
		Gate: p.gate, Store: p.st, Install: p.src, Denials: denials, Comments: p.fg, Poster: p.fg,
		Fencers: []halt.Fencer{p.fence}, Now: now, Rand: rand.NewChaCha8([32]byte{11}), Logger: log,
	}, halt.Config{InstallID: installID, Forge: fake.ForgeName, FactoryActorID: p.fg.FactoryActor().ID})
	if err != nil {
		t.Fatal(err)
	}
	scope, err := loop.NewStaticScope(fake.ForgeName, []string{hintInstall}, []string{string(p.opsRepo), string(p.appRepo), string(p.otherRepo)})
	if err != nil {
		t.Fatal(err)
	}
	p.v = p.newVerifier(denials, scope, log, now, o)
	routerAuthz, err := authz.New(authz.Config{Forge: fake.ForgeName, InstallID: installID}, noRoles{}, denials, now)
	if err != nil {
		t.Fatal(err)
	}
	router, err := loop.NewRouter(loop.RouterDeps{
		Authz: routerAuthz, Reader: p.fg, Now: now, Logger: log, IssueVerbs: p.svc.Verbs(), Fence: p.gate,
		ChangeVerbs: p.v.Verbs(),
	}, loop.RouterConfig{
		Forge:        fake.ForgeName,
		PerPrincipal: loop.Limit{Burst: 1000, Every: time.Second}, PerRepo: loop.Limit{Burst: 1000, Every: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	events, err := loop.NewEvents(loop.EventsDeps{Store: p.st, Scope: scope, Reader: p.fg, Commands: router, Logger: log, Fence: p.gate},
		loop.EventsConfig{Forge: fake.ForgeName, InstallationID: hintInstall})
	if err != nil {
		t.Fatal(err)
	}
	p.lp, err = loop.New(loop.Deps{
		Store: p.st, Now: now, Logger: log, Handlers: events.Handlers(),
		Sleep:  func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Jitter: func() float64 { return 0.5 },
	}, loop.Config{Owner: "w1", MaxAttempts: 4, BackoffBase: time.Second, BackoffMax: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.svc.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	return p
}

// config is the install config at revision with the given admins and the plane's control issue.
func (p *plane) config(revision string, admins ...forge.Actor) *install.Config {
	p.t.Helper()
	ids := make([]string, len(admins))
	for i, a := range admins {
		ids[i] = a.ID
	}
	return installConfig(p.t, revision, ids, string(p.opsRepo), p.ctl.Number)
}

// commit stores a commit on the app repository whose whole tree is files.
func (p *plane) commit(parents []string, files map[string]string, msg string) string {
	p.t.Helper()
	var es []gittree.Entry
	for path, data := range files {
		es = append(es, gittree.Entry{Path: path, Mode: gittree.ModeBlob, Data: []byte(data)})
	}
	sha, err := p.fg.CommitTree(p.t.Context(), p.appRepo, parents, msg, es)
	if err != nil {
		p.t.Fatal(err)
	}
	return sha
}

// setMain commits tree on top of main (or as its first commit) and moves main to it.
func (p *plane) setMain(tree map[string]string) {
	p.t.Helper()
	var parents []string
	if cur, err := p.fg.ResolveRef(p.t.Context(), p.appRepo, "refs/heads/main"); err == nil {
		parents = []string{cur}
	}
	p.mainTree = maps.Clone(tree)
	sha := p.commit(parents, tree, "main")
	if err := p.fg.SetRef(p.t.Context(), p.appRepo, "refs/heads/main", sha); err != nil {
		p.t.Fatal(err)
	}
	if p.v != nil {
		p.putPolicyRow()
	}
}

// addPR commits a branch on main that adds files, opens a pull request from it and returns it with its node ID.
func (p *plane) addPR(author forge.Actor, files map[string]string) pullRequest {
	p.t.Helper()
	ctx := p.t.Context()
	main, err := p.fg.ResolveRef(ctx, p.appRepo, "refs/heads/main")
	if err != nil {
		p.t.Fatal(err)
	}
	tree := maps.Clone(p.mainTree)
	maps.Copy(tree, files)
	p.branches++
	ref := "refs/heads/work-" + strconv.Itoa(p.branches)
	if err = p.fg.SetRef(ctx, p.appRepo, ref, p.commit([]string{main}, tree, "change")); err != nil {
		p.t.Fatal(err)
	}
	pr, err := p.fg.AddPullRequest(ctx, p.appRepo, author, p.appRepo, ref, "main")
	if err != nil {
		p.t.Fatal(err)
	}
	is, err := p.fg.GetIssue(ctx, p.appRepo, pr.Number)
	if err != nil || !is.IsPullRequest || is.NodeID == "" {
		p.t.Fatalf("issue view of the pull request: %+v, %v", is, err)
	}
	p.trees[pr.Number] = tree
	return pullRequest{PullRequest: pr, Node: is.NodeID, Files: files}
}

// rebase moves the pull request onto the current main, as a rebase and force-push would, queues it again and returns its
// new candidate.
func (p *plane) rebase(pr pullRequest) string {
	p.t.Helper()
	main, err := p.fg.ResolveRef(p.t.Context(), p.appRepo, "refs/heads/main")
	if err != nil {
		p.t.Fatal(err)
	}
	tree := maps.Clone(p.mainTree)
	maps.Copy(tree, pr.Files)
	if err = p.fg.SetPullRequestHead(p.t.Context(), p.appRepo, pr.Number, p.commit([]string{main}, tree, "rebased")); err != nil {
		p.t.Fatal(err)
	}
	p.trees[pr.Number] = tree
	return p.queue(pr)
}

// head is the pull request's current head.
func (p *plane) head(pr pullRequest) string {
	p.t.Helper()
	cur, err := p.fg.GetPullRequest(p.t.Context(), p.appRepo, pr.Number)
	if err != nil {
		p.t.Fatal(err)
	}
	return cur.HeadSHA
}

// say posts a comment as author on the issue or pull request.
func (p *plane) say(author forge.Actor, repo forge.RepoID, number int, body string) forge.Comment {
	p.t.Helper()
	c, err := p.fg.AddComment(p.t.Context(), repo, number, author, body)
	if err != nil {
		p.t.Fatal(err)
	}
	return c
}

// deliver enqueues what webhook ingest would for the comment, named by name.
func (p *plane) deliver(name string, c forge.Comment) {
	p.t.Helper()
	p.deliverHint(name, forge.EventHint{
		Event: "issue_comment", Action: "created", InstallationID: hintInstall, RepositoryID: string(c.Repo),
		Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(c.Issue)},
	})
}

func (p *plane) deliverHint(name string, h forge.EventHint) {
	p.t.Helper()
	hint, err := json.Marshal(h)
	if err != nil {
		p.t.Fatal(err)
	}
	payload := `{"v":1,"forge":"` + fake.ForgeName + `","delivery_id":"` + name + `","hint":` + string(hint) + `}`
	if err := p.st.Tx(p.t.Context(), func(ctx context.Context, tx store.Txn) error {
		return tx.Enqueue(ctx, store.WorkItem{Key: "delivery/" + fake.ForgeName + "/sha256-" + name, Kind: loop.KindForgeEvent, Payload: []byte(payload)})
	}); err != nil {
		p.t.Fatal(err)
	}
}

// drain steps the loop until nothing is ready.
func (p *plane) drain() {
	p.t.Helper()
	for range 100 {
		n, err := p.lp.Step(p.t.Context())
		if err != nil {
			p.t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
	p.t.Fatal("the loop did not settle")
}

// approve posts "/lightsout approve-lights-on <revision>" on the pull request as author, delivers it and runs the loop.
// The revision is the one the verifier requires (see lightsOnRevision).
func (p *plane) approve(author forge.Actor, pr pullRequest, revision string) forge.Comment {
	p.t.Helper()
	c := p.say(author, p.appRepo, pr.Number, "/lightsout approve-lights-on "+revision)
	p.deliver("d-"+c.ID, c)
	p.drain()
	return c
}

// command posts a halt or resume on the control issue as author, delivers it and runs the loop.
func (p *plane) command(author forge.Actor, verb, revision string) forge.Comment {
	p.t.Helper()
	return p.commandAt(author, p.opsRepo, p.ctl.Number, verb, revision, p.opsRepo)
}

// commandAt posts a halt or resume on the issue or pull request of repo as author, delivers it with a hint that names
// hintRepo and runs the loop.
func (p *plane) commandAt(author forge.Actor, repo forge.RepoID, number int, verb, revision string, hintRepo forge.RepoID) forge.Comment {
	p.t.Helper()
	c := p.say(author, repo, number, "/lightsout "+verb+" "+revision)
	p.deliverHint("d-"+c.ID, forge.EventHint{
		Event: "issue_comment", Action: "created", InstallationID: hintInstall, RepositoryID: string(hintRepo),
		Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(c.Issue)},
	})
	p.drain()
	return c
}

// grants are the authorization decisions of the decision chain. The chain also holds the verifier's state transitions.
func (p *plane) grants() []audit.Entry {
	p.t.Helper()
	es, err := p.st.Decisions().Read(p.t.Context(), 1, 1000)
	if err != nil {
		p.t.Fatal(err)
	}
	return slices.DeleteFunc(es, func(e audit.Entry) bool { return e.Action != audit.ActionDecision })
}

// denials are the entries of the denial chain.
func (p *plane) denials() []audit.Entry {
	p.t.Helper()
	es, err := p.st.Denials().Read(p.t.Context(), 1, 1000)
	if err != nil {
		p.t.Fatal(err)
	}
	return es
}

// wantDenial checks that the denial chain holds exactly one new entry since before, with the reason and the decision ID of c.
func (p *plane) wantDenial(before int, c forge.Comment, reason authz.Reason) {
	p.t.Helper()
	es := p.denials()
	if len(es) != before+1 {
		p.t.Fatalf("denials = %d entries, want %d (one new)", len(es), before+1)
	}
	e := es[len(es)-1]
	if got := e.Attrs["denial_reason"]; got != string(reason) {
		p.t.Errorf("denial reason = %q, want %q", got, reason)
	}
	if got, want := e.Attrs["decision_id"], fake.ForgeName+":issue-comment:"+c.ID; got != want {
		p.t.Errorf("denial decision = %q, want %q", got, want)
	}
}

// wantGrants checks that the decision chain holds exactly n entries.
func (p *plane) wantGrants(n int) {
	p.t.Helper()
	if got := len(p.grants()); got != n {
		p.t.Fatalf("decision chain = %d entries, want %d", got, n)
	}
}

// haltState is the current halt state.
func (p *plane) haltState() halt.State {
	p.t.Helper()
	var s halt.State
	if err := p.st.Tx(p.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var err error
		s, _, err = halt.Load(ctx, tx, installID)
		return err
	}); err != nil {
		p.t.Fatal(err)
	}
	return s
}

// wantHalt checks the halt state.
func (p *plane) wantHalt(halted bool, generation uint64) {
	p.t.Helper()
	s := p.haltState()
	if s.Halted != halted || s.Generation != generation {
		p.t.Fatalf("halt state = halted %v, generation %d; want halted %v, generation %d", s.Halted, s.Generation, halted, generation)
	}
}

// mustRevision is the halt revision of a generation of this installation, as an admin reads it from the notice.
func (p *plane) mustRevision(generation uint64) string {
	p.t.Helper()
	s := p.haltState()
	rev, err := halt.Revision(installID, s.Epoch, generation)
	if err != nil {
		p.t.Fatal(err)
	}
	return rev
}
