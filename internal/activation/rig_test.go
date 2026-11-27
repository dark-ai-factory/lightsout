// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
)

const (
	forgeName  = "fake"
	installID  = "inst-1"
	buildVer   = "test-build"
	wfRevision = "a4ac7e7ccc7544f12d78ba75fd84289a903511f3"
)

var installRev = strings.Repeat("e", 40)

// ---- stores ----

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
			t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL activation tests")
		}
		fn(t, func(t *testing.T, clock func() time.Time) store.Store {
			t.Helper()
			return openPG(t, base, clock)
		})
	})
}

// openPG creates a database of its own, migrates it and opens a store on it. The database is dropped by its exact
// name when the test ends.
func openPG(t *testing.T, base string, clock func() time.Time) store.Store {
	t.Helper()
	st, _ := openPGNamed(t, base, clock)
	return st
}

// openPGNamed is openPG that also returns the name of the database it created.
func openPGNamed(t *testing.T, base string, clock func() time.Time) (store.Store, string) {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_a_" + hex.EncodeToString(b[:])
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
		URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler),
		// Small pools: these subtests run in parallel with the store and loop suites against one server, and every
		// connection of the pinned pools is held open for the life of the store.
		MaxConns: 4, ReservedConns: 1, HoldoutConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, name
}

// awaitLockWaiter returns a channel that is closed when some session of database db is waiting for a lock, or when
// ctx is done, or after a hard deadline (which fails the test).
func awaitLockWaiter(ctx context.Context, t *testing.T, base, db string) <-chan struct{} {
	t.Helper()
	ready := make(chan struct{})
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to PostgreSQL: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	t.Cleanup(func() {
		wg.Wait()
		_ = conn.Close(context.WithoutCancel(ctx))
	})
	go func() {
		defer wg.Done()
		defer close(ready)
		deadline := time.NewTimer(30 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(3 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-deadline.C:
				t.Error("no session waited for a lock within 30s")
				return
			case <-tick.C:
			}
			var waiting bool
			err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = $1 AND wait_event_type = 'Lock')", db).Scan(&waiting)
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("poll lock waiters: %v", err)
				}
				return
			}
			if waiting {
				return
			}
		}
	}()
	return ready
}

// ---- fakes ----

// gates is a fake activation.GateEvidence.
type gates struct {
	mu    sync.Mutex
	ok    bool
	err   error
	calls int
	paths []string
	// mandatory are the mandatory gate names of the TRUSTED policy for paths, as the last call saw them.
	mandatory []string
}

func (g *gates) ProposalGates(_ context.Context, trusted *contract.Policy, _ forge.RepoID, _ int, _ string, paths []string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.paths = slices.Clone(paths)
	if trusted == nil {
		return false, errors.New("no trusted policy")
	}
	eff, err := trusted.Resolve(paths)
	if err != nil {
		return false, err
	}
	g.mandatory = nil
	for _, list := range [][]contract.Obligation{eff.VerifyGates, eff.UnionGates} {
		for i := range list {
			if list[i].Gate.Mandatory {
				g.mandatory = append(g.mandatory, list[i].Gate.Name)
			}
		}
	}
	slices.Sort(g.mandatory)
	return g.ok, g.err
}

func (g *gates) set(ok bool, err error) {
	g.mu.Lock()
	g.ok, g.err = ok, err
	g.mu.Unlock()
}

// registry registers every gate except the checks in missing.
type registry struct{ missing map[string]bool }

func (r registry) Registered(_ context.Context, ref contract.GateRef) (bool, error) {
	return !r.missing[ref.CheckID], nil
}

// ---- the rig ----

type rigOpts struct {
	owners  string   // the CODEOWNERS text of the main branch
	missing []string // gate checks the registry does not know
	extra   map[string]string
	// wrap lets a test put a decorator around the forge the activator reads from.
	wrap func(*fake.Forge) activation.Forge
}

const defaultOwners = "* @carol\n/svc-a/ @alice\n/svc-b/ @bob\n"

type rig struct {
	t      *testing.T
	clock  *storetest.Clock
	st     store.Store
	fg     *fake.Forge
	repo   forge.RepoID
	gates  *gates
	act    *activation.Activator
	deps   activation.Deps
	cfg    activation.Config
	router *loop.Router
	logs   *logBuf

	alice, bob, carol, dave, onboarder, bot forge.Actor

	main   map[string]string // the tree of the default branch
	branch int
	work   int
}

type logBuf struct {
	mu sync.Mutex
	sb strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sb.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sb.String()
}

func baseline() contract.Baseline {
	g := func(check string) contract.Gate {
		return contract.Gate{
			Name:      check,
			GateRef:   contract.GateRef{ProducerID: "github-app:1", WorkflowID: "900", WorkflowRevision: wfRevision, CheckID: check},
			Mandatory: true,
		}
	}
	return contract.Baseline{
		Verify: []contract.Gate{g("secret-scan")}, Union: []contract.Gate{g("smoke")},
		Reviewers: []string{"pr-reviewer", "security-reviewer"}, SecurityReviewer: "security-reviewer", PRReviewer: "pr-reviewer",
		Protected: []string{"CODEOWNERS", ".github/CODEOWNERS", "docs/CODEOWNERS", "oracle/**", ".github/workflows/**"},
	}
}

func defaults() contract.Defaults {
	return contract.Defaults{SwitchStaleDays: 45, SwitchAbandonedDays: 90, ReviewBudgetLines: 400, TrainCadenceMinutes: 1440}
}

func newRig(t *testing.T, mk storeMaker, mod ...func(*rigOpts)) *rig {
	t.Helper()
	o := rigOpts{owners: defaultOwners}
	for _, m := range mod {
		m(&o)
	}
	ctx := t.Context()
	clock := storetest.NewClock()
	now := func() time.Time { return clock.Now().UTC() }
	r := &rig{t: t, clock: clock, st: mk(t, clock.Now), gates: &gates{ok: true}}
	r.fg = fake.New(now)
	var err error
	if r.repo, err = r.fg.AddRepo(ctx, "app", false); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct {
		dst   *forge.Actor
		login string
		kind  forge.ActorKind
		write bool
	}{
		{&r.alice, "alice", forge.ActorUser, true},
		{&r.bob, "bob", forge.ActorUser, true},
		{&r.carol, "carol", forge.ActorUser, true},
		{&r.dave, "dave", forge.ActorUser, true},
		{&r.onboarder, "onboarder", forge.ActorBot, true},
		{&r.bot, "robot", forge.ActorBot, true},
	} {
		if *a.dst, err = r.fg.AddActor(ctx, a.login, a.kind); err != nil {
			t.Fatal(err)
		}
		if err = r.fg.SetRepoPermission(ctx, r.repo, a.dst.ID, forge.PermWrite); err != nil {
			t.Fatal(err)
		}
	}
	r.main = map[string]string{
		"CODEOWNERS": o.owners, "README.md": "hello\n", "svc-a/main.go": "package a\n", "svc-b/main.go": "package b\n",
	}
	for k, v := range o.extra {
		r.main[k] = v
	}
	r.setMain(r.commit(r.mainSHA(), r.main))

	buf := &logBuf{}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.logs = buf
	denials, err := audit.New(r.st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	parser, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	reg := registry{missing: map[string]bool{}}
	for _, m := range o.missing {
		reg.missing[m] = true
	}
	var af activation.Forge = r.fg
	if o.wrap != nil {
		af = o.wrap(r.fg)
	}
	r.deps = activation.Deps{
		Forge: af, Identities: r.fg, State: r.st, Denials: denials, Clock: now, Parser: parser, Gates: r.gates,
	}
	r.cfg = activation.Config{
		Forge: forgeName, InstallID: installID, InstallRevision: installRev, BuildVersion: buildVer,
		Baseline: baseline(), Defaults: defaults(), Registry: reg,
		DefaultBranch: r.fg.DefaultBranch,
	}
	r.act, err = activation.New(r.deps, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	az, err := authz.New(authz.Config{Forge: forgeName, InstallID: installID}, codeowners.NewRoleSource(nil, r.fg), denials, now)
	if err != nil {
		t.Fatal(err)
	}
	r.router, err = loop.NewRouter(loop.RouterDeps{
		Authz: az, Reader: r.fg, Now: now, Logger: log, ChangeVerbs: []loop.ChangeVerb{r.act.Verb()},
	}, loop.RouterConfig{
		Forge:        forgeName,
		PerPrincipal: loop.Limit{Burst: 1000, Every: time.Second}, PerRepo: loop.Limit{Burst: 1000, Every: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// activator builds another activator over the rig's forge and store, with the configuration changed by mod.
func (r *rig) activator(mod func(*activation.Config)) *activation.Activator {
	r.t.Helper()
	cfg := r.cfg
	mod(&cfg)
	a, err := activation.New(r.deps, cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

// ---- forge helpers ----

func entries(files map[string]string) []gittree.Entry {
	out := make([]gittree.Entry, 0, len(files))
	for p, d := range files {
		out = append(out, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(d)})
	}
	return out
}

func clone(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (r *rig) mainSHA() string {
	r.t.Helper()
	sha, err := r.fg.ResolveRef(r.t.Context(), r.repo, "main")
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

func (r *rig) commit(parent string, files map[string]string) string {
	r.t.Helper()
	sha, err := r.fg.CommitTree(r.t.Context(), r.repo, []string{parent}, "c", entries(files))
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

func (r *rig) setMain(sha string) {
	r.t.Helper()
	if err := r.fg.SetRef(r.t.Context(), r.repo, "refs/heads/main", sha); err != nil {
		r.t.Fatal(err)
	}
}

// edit returns a copy of the main tree with edit applied. A nil value deletes the path.
func (r *rig) edit(changes map[string]*string) map[string]string {
	out := clone(r.main)
	for p, v := range changes {
		if v == nil {
			delete(out, p)
		} else {
			out[p] = *v
		}
	}
	return out
}

func s(v string) *string { return &v }

// pr commits tree on top of main, opens a pull request from a new branch and returns the pull request number.
func (r *rig) pr(author forge.Actor, tree map[string]string) (int, string) {
	r.t.Helper()
	ctx := r.t.Context()
	r.branch++
	ref := "refs/heads/feat" + string(rune('a'+r.branch))
	sha := r.commit(r.mainSHA(), tree)
	if err := r.fg.SetRef(ctx, r.repo, ref, sha); err != nil {
		r.t.Fatal(err)
	}
	pull, err := r.fg.AddPullRequest(ctx, r.repo, author, r.repo, ref, "main")
	if err != nil {
		r.t.Fatal(err)
	}
	return pull.Number, sha
}

// advance moves the head of the pull request to a new commit on main whose svc-a contract declares an advisory gate
// named check.
func (r *rig) advance(pr int, check string) {
	r.t.Helper()
	head := r.commit(r.mainSHA(), r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate(check, false))))}))
	if err := r.fg.SetPullRequestHead(r.t.Context(), r.repo, pr, head); err != nil {
		r.t.Fatal(err)
	}
}

// say posts a comment as author and routes it through the real router into a store transaction.
func (r *rig) say(pr int, author forge.Actor, body string) (loop.ReplyCode, error) {
	r.t.Helper()
	r.clock.Advance(time.Second)
	c, err := r.fg.AddComment(r.t.Context(), r.repo, pr, author, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.route(c)
}

func (r *rig) route(c forge.Comment) (loop.ReplyCode, error) {
	r.t.Helper()
	r.work++
	fn, code, err := r.router.Route(r.t.Context(), c, string(r.repo), "work-"+c.ID+"-"+string(rune('a'+r.work%26)))
	if err != nil || fn == nil {
		return code, err
	}
	return "", r.st.Tx(r.t.Context(), fn)
}

func (r *rig) comment(pr int, author forge.Actor, body string) forge.Comment {
	r.t.Helper()
	r.clock.Advance(time.Second)
	c, err := r.fg.AddComment(r.t.Context(), r.repo, pr, author, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

func command(rev string) string { return "/lightsout activate-contract " + rev }

// prepare plans, failing the test on any error.
func (r *rig) prepare(pr int) *activation.Plan {
	r.t.Helper()
	p, err := r.act.Prepare(r.t.Context(), r.repo, pr)
	if err != nil {
		r.t.Fatalf("Prepare: %v", err)
	}
	return p
}

func blockedReason(err error) activation.Reason {
	var be *activation.BlockedError
	if errors.As(err, &be) {
		return be.Reason
	}
	return ""
}

// approveArea has author approve the area owning path, and requires the intake to succeed.
func (r *rig) approveArea(pr int, author forge.Actor, path string) {
	r.t.Helper()
	p := r.prepare(pr)
	rev := areaOf(r.t, p, path).Revision
	code, err := r.say(pr, author, command(rev))
	if err != nil || code != "" {
		r.t.Fatalf("approval of %s by %s: code %q, error %v", path, author.Login, code, err)
	}
}

func areaOf(t *testing.T, p *activation.Plan, path string) activation.Area {
	t.Helper()
	for _, a := range p.Areas() {
		if slices.Contains(a.Paths, path) {
			return a
		}
	}
	t.Fatalf("no area holds %q: %+v", path, p.Areas())
	return activation.Area{}
}

// approve runs Approve and its transaction.
func (r *rig) approve(pr int, sha string) error {
	r.t.Helper()
	fn, err := r.act.Approve(r.t.Context(), r.repo, pr, sha)
	if err != nil {
		return err
	}
	return r.st.Tx(r.t.Context(), fn)
}

// merge lands the pull request with tree as the merged tree and returns the merged commit.
func (r *rig) merge(pr int, headSHA string, tree map[string]string) forge.ObservedMerge {
	r.t.Helper()
	ctx := r.t.Context()
	merged, err := r.fg.CommitTree(ctx, r.repo, []string{r.mainSHA(), headSHA}, "merge", entries(tree))
	if err != nil {
		r.t.Fatal(err)
	}
	m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: headSHA, MergedCommit: merged, MergedBy: r.carol}
	if err = r.fg.RecordMerge(ctx, r.repo, m); err != nil {
		r.t.Fatal(err)
	}
	r.main = clone(tree)
	return m
}

func (r *rig) observe(m forge.ObservedMerge) error {
	r.t.Helper()
	fn, err := r.act.Observe(r.t.Context(), r.repo, m)
	if err != nil {
		return err
	}
	return r.st.Tx(r.t.Context(), fn)
}

// ---- reading state ----

func (r *rig) repoRow() (store.Row, bool) {
	r.t.Helper()
	var row store.Row
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindRepo, string(r.repo))
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return store.Row{}, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return row, true
}

func (r *rig) changeRow(pr int) (store.Row, bool) {
	r.t.Helper()
	issue, err := r.fg.GetIssue(r.t.Context(), r.repo, pr)
	if err != nil {
		r.t.Fatal(err)
	}
	var row store.Row
	err = r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindChange, issue.NodeID)
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return store.Row{}, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return row, true
}

func (r *rig) putRow(row store.Row) {
	r.t.Helper()
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, err := tx.Put(ctx, row, 0, "")
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) entries(b audit.Backend) []audit.Entry {
	r.t.Helper()
	es, err := b.Read(r.t.Context(), 1, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

// grants returns the granted decision entries of the decision chain.
func (r *rig) grants() []audit.Entry {
	r.t.Helper()
	var out []audit.Entry
	es := r.entries(r.st.Decisions())
	for i := range es {
		if e := &es[i]; e.Action == audit.ActionDecision && e.Decision != nil && e.Decision.Verdict == audit.VerdictGranted {
			out = append(out, *e)
		}
	}
	return out
}

// transitions returns the state-transition entries to the named state.
func (r *rig) transitions(to string) []audit.Entry {
	r.t.Helper()
	var out []audit.Entry
	es := r.entries(r.st.Decisions())
	for i := range es {
		if e := &es[i]; e.Action == audit.ActionStateTransition && e.Target == to {
			out = append(out, *e)
		}
	}
	return out
}

func (r *rig) denialReasons() []string {
	r.t.Helper()
	var out []string
	es := r.entries(r.st.Denials())
	for i := range es {
		out = append(out, es[i].Attrs["denial_reason"])
	}
	return out
}

// pathsDigest is authz's paths_digest: SHA-256 over the sorted paths, each prefixed with its 8-byte big-endian length.
func pathsDigest(paths []string) string {
	ps := slices.Clone(paths)
	slices.Sort(ps)
	h := sha256.New()
	for _, p := range ps {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---- contract text ----

func contractYAML(extra string) string {
	return "apiVersion: factory/v1alpha1\nkind: Contract\npaths:\n  writable: ['**']\n" + extra
}

func verifyGate(check string, mandatory bool) string {
	m := "false"
	if mandatory {
		m = "true"
	}
	return "    - name: " + check + "\n      producerId: github-app:1\n      workflowId: 7\n      workflowRevision: " + wfRevision +
		"\n      checkId: " + check + "\n      mandatory: " + m + "\n"
}

func withGates(items ...string) string {
	return "gates:\n  verify:\n" + strings.Join(items, "")
}

func oracleGate(path, sha string) string {
	return "gates:\n  darkMergeOracle:\n    producerId: github-app:1\n    workflowId: 7\n    workflowRevision: " + wfRevision +
		"\n    checkId: oracle\n    observables: [writes]\n    caseManifest: {path: " + path + ", sha256: " + sha + "}\n"
}

const manifestJSON = `{"schema":"lightsout.oracle-cases/v1","cases":[{"id":"a","fixture":"sha256:` +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `"}],"boundaries":[{"name":"b","observable":"writes"}],"covers":["**"]}`

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// bootstrap activates generation 1: a root contract and one for svc-a, proposed by the onboarder bot, approved by
// both owners and merged. It returns the merged commit.
func (r *rig) bootstrap() forge.ObservedMerge {
	r.t.Helper()
	m := r.bootstrapMerge()
	if err := r.observe(m); err != nil {
		r.t.Fatalf("bootstrap observe: %v", err)
	}
	return m
}

// bootstrapMerge approves and merges the generation 0 proposal but does not observe the merge, so no repo row exists.
func (r *rig) bootstrapMerge() forge.ObservedMerge {
	r.t.Helper()
	tree := r.edit(map[string]*string{
		".factory.yaml":       s(contractYAML(withGates(verifyGate("build", true)))),
		"svc-a/.factory.yaml": s(contractYAML("")),
	})
	pr, head := r.pr(r.onboarder, tree)
	r.approveArea(pr, r.carol, ".factory.yaml")
	r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
	if err := r.approve(pr, head); err != nil {
		r.t.Fatalf("bootstrap approve: %v", err)
	}
	return r.merge(pr, head, tree)
}

// scenario is one named case that runs against every store.
type scenario struct {
	name string
	run  func(t *testing.T, mk storeMaker)
}

// forEachScenario runs every scenario, as a subtest, against every store.
func forEachScenario(t *testing.T, list ...scenario) {
	t.Helper()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		for _, sc := range list {
			t.Run(sc.name, func(t *testing.T) { sc.run(t, mk) })
		}
	})
}
