// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
	"github.com/elliott-davis/lightsout/internal/verify"
)

const (
	forgeName  = "fake"
	installID  = "inst-1"
	buildVer   = "test-build"
	wfRevision = "a4ac7e7ccc7544f12d78ba75fd84289a903511f3"
	wfPath     = ".github/workflows/gate.yml"
	contractHd = "apiVersion: factory/v1alpha1\nkind: Contract\n"
	rootYAML   = contractHd + "paths:\n  writable: ['**']\n"
	ownersFile = "* @carol\n/svc/a/ @alice\n"
)

var installRev = strings.Repeat("e", 40)

type storeMaker func(t *testing.T, clock func() time.Time) store.Store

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
			t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL verify tests")
		}
		fn(t, func(t *testing.T, clock func() time.Time) store.Store { t.Helper(); return openPG(t, base, clock) })
	})
}

// memOnly runs fn against the in-memory store only.
func memOnly(t *testing.T, fn func(t *testing.T, r *rig)) {
	t.Helper()
	t.Parallel()
	fn(t, newRig(t, func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		st, err := memstore.New(clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}))
}

func openPG(t *testing.T, base string, clock func() time.Time) store.Store {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_v_" + hex.EncodeToString(b[:])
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
		MaxConns: 4, ReservedConns: 1, HoldoutConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// ---- fakes of the verifier's sources ----

type fakePolicy struct {
	mu     sync.Mutex
	active *activation.Active
	err    error
}

func (f *fakePolicy) Active(context.Context, forge.RepoID) (*activation.Active, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	a := *f.active
	return &a, nil
}

type fakeInstall struct{ rev string }

func (f *fakeInstall) InstallRevision(context.Context, forge.RepoID) (string, error) {
	return f.rev, nil
}

type planInfo struct {
	view intake.PlanView
	pr   string
}

type fakePlans struct {
	mu sync.Mutex
	by map[int]planInfo
}

func (f *fakePlans) PullRequestPlan(_ context.Context, _ forge.RepoID, pr forge.PullRequest) (intake.PlanView, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.by[pr.Number]
	return p.view, p.pr, ok, nil
}

type fakeProposals struct{ nodes map[string]bool }

func (f *fakeProposals) IsProposal(_ context.Context, _ forge.RepoID, node string) (bool, error) {
	return f.nodes[node], nil
}

type fakeHalt struct {
	mu     sync.Mutex
	halted bool
	// armed makes the state flip to halted after the first read that follows [fakeHalt.armFlip].
	armed, seen bool
	// gen counts transitions, like the real halt state's generation; it is the revision.
	gen int
}

func (f *fakeHalt) HaltedNow(ctx context.Context) (bool, error) {
	h, _, err := f.StateNow(ctx)
	return h, err
}

func (f *fakeHalt) StateNow(context.Context) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.armed {
		if f.seen && !f.halted {
			f.halted = true
			f.gen++
		}
		f.seen = true
	}
	return f.halted, "rev-" + strconv.Itoa(f.gen), nil
}

// armFlip makes the next read answer as before and every read after it answer halted: a halt that comes while a
// re-read is under way.
func (f *fakeHalt) armFlip() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed, f.seen = true, false
}

func (f *fakeHalt) Halted(ctx context.Context, _ store.Txn) (bool, error) { return f.HaltedNow(ctx) }

func (f *fakeHalt) set(h bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.halted != h {
		f.gen++
	}
	f.halted, f.armed = h, false
}

type repos []string

func (r repos) Repositories() []string { return r }

type recorder struct {
	mu     sync.Mutex
	merges []verify.MergeObservation
	runs   []verify.RunCompletion
}

func (r *recorder) MergeObserved(_ context.Context, _ forge.RepoID, m verify.MergeObservation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.merges = append(r.merges, m)
	return nil
}

func (r *recorder) RunCompleted(_ context.Context, run verify.RunCompletion) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, run)
	return nil
}

// flakyForge is the fake forge with a Commits answer that is cut short for chosen heads.
type flakyForge struct {
	*fake.Forge
	mu        sync.Mutex
	shortHead map[string]bool
	// enqueues and execCalls count the calls of Enqueue and ListJobExecutions.
	enqueues, execCalls int
	// afterCreate, when set, runs after each check run is written.
	afterCreate func(forge.CheckRunInput)
	// hideMerges makes ObservedMerges answer nothing, as a forge that has not reported a merge yet. frozen, when set,
	// is the answer of MergeGroups: a listing that lags behind the forge.
	hideMerges bool
	frozen     []forge.MergeGroup
	isFrozen   bool
	// staleCalls makes the next calls of MergeGroups answer the frozen listing even after [flakyForge.thawGroups].
	staleCalls int
	// groupsErr, when set, is what MergeGroups answers, as a transient failure.
	groupsErr error
	// execErr, when set, is what ListJobExecutions answers.
	execErr error
	// enqueueNeedsPass makes Enqueue fail unless the head's latest factory verify run is a completed success.
	enqueueNeedsPass bool
	// groupCalls counts MergeGroups per repository and runCalls the ListCheckRuns calls.
	groupCalls map[forge.RepoID]int
	runCalls   int
	// addLabelsErr and removeLabelErr, when set, are what AddLabels and RemoveLabel answer. labelCalls counts the
	// calls that reached the forge, by "add" and "remove".
	addLabelsErr, removeLabelErr error
	labelCalls                   map[string]int
	// listRunsErr, when set, is what ListCheckRuns answers. updateErrs are what the next UpdateCheckRun calls answer,
	// one each, and updateErr what every one answers once they are used. updateCalls counts the calls. beforeUpdate,
	// when set, runs before each update is made, as a racing writer would.
	listRunsErr  error
	updateErrs   []error
	updateErr    error
	updateCalls  int
	beforeUpdate func()
	// mergesErr, when set, is what ObservedMerges answers.
	mergesErr error
}

func (f *flakyForge) AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error {
	f.mu.Lock()
	err := f.addLabelsErr
	f.countLabelCall("add")
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.Forge.AddLabels(ctx, repo, number, labels...)
}

func (f *flakyForge) RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error {
	f.mu.Lock()
	err := f.removeLabelErr
	f.countLabelCall("remove")
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.Forge.RemoveLabel(ctx, repo, number, label)
}

func (f *flakyForge) countLabelCall(kind string) {
	if f.labelCalls == nil {
		f.labelCalls = map[string]int{}
	}
	f.labelCalls[kind]++
}

// labelCallCount is how many AddLabels ("add") or RemoveLabel ("remove") calls reached the forge.
func (f *flakyForge) labelCallCount(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.labelCalls[kind]
}

func (f *flakyForge) setLabelErrors(add, remove error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addLabelsErr, f.removeLabelErr = add, remove
}

func (f *flakyForge) UpdateCheckRun(ctx context.Context, repo forge.RepoID, id string, status forge.CheckStatus, conclusion forge.CheckConclusion, out *forge.CheckOutput) (forge.CheckRun, error) {
	f.mu.Lock()
	f.updateCalls++
	hook := f.beforeUpdate
	err := f.updateErr
	if len(f.updateErrs) > 0 {
		err, f.updateErrs = f.updateErrs[0], f.updateErrs[1:]
	}
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return forge.CheckRun{}, err
	}
	return f.Forge.UpdateCheckRun(ctx, repo, id, status, conclusion, out)
}

func (f *flakyForge) updateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updateCalls
}

// flakyRules reads the branch rules from the forge fake, and fails them on demand: err, when set, is what every read
// answers. reads counts the calls, so a test can tell that a read was made.
type flakyRules struct {
	inner interface {
		BranchRules(context.Context, forge.RepoID, string) (forge.BranchRules, error)
	}
	mu    sync.Mutex
	reads int
	err   error
}

func (f *flakyRules) BranchRules(ctx context.Context, repo forge.RepoID, branch string) (forge.BranchRules, error) {
	f.mu.Lock()
	f.reads++
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return forge.BranchRules{}, err
	}
	return f.inner.BranchRules(ctx, repo, branch)
}

func (f *flakyRules) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *flakyRules) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// forgeCalls is the number of MergeGroups and ListCheckRuns calls so far.
func (f *flakyForge) forgeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.runCalls
	for _, c := range f.groupCalls {
		n += c
	}
	return n
}

// groupCallsOf is the number of MergeGroups calls for repo.
func (f *flakyForge) groupCallsOf(repo forge.RepoID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.groupCalls[repo]
}

func (f *flakyForge) ListCheckRuns(ctx context.Context, repo forge.RepoID, sha string) ([]forge.CheckRun, error) {
	f.mu.Lock()
	f.runCalls++
	err := f.listRunsErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.Forge.ListCheckRuns(ctx, repo, sha)
}

func (f *flakyForge) ObservedMerges(ctx context.Context, repo forge.RepoID) ([]forge.ObservedMerge, error) {
	f.mu.Lock()
	hide, err := f.hideMerges, f.mergesErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if hide {
		return nil, nil
	}
	return f.Forge.ObservedMerges(ctx, repo)
}

func (f *flakyForge) MergeGroups(ctx context.Context, repo forge.RepoID) ([]forge.MergeGroup, error) {
	f.mu.Lock()
	if f.groupCalls == nil {
		f.groupCalls = map[forge.RepoID]int{}
	}
	f.groupCalls[repo]++
	if f.groupsErr != nil {
		err := f.groupsErr
		f.mu.Unlock()
		return nil, err
	}
	frozen, is := f.frozen, f.isFrozen
	if f.staleCalls > 0 {
		f.staleCalls--
		is = true
	}
	f.mu.Unlock()
	if is {
		return slices.Clone(frozen), nil
	}
	return f.Forge.MergeGroups(ctx, repo)
}

// setHideMerges hides or shows the observed merges.
func (f *flakyForge) setHideMerges(h bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hideMerges = h
}

// freezeGroups makes MergeGroups answer what it answers now, until [flakyForge.thawGroups].
func (f *flakyForge) freezeGroups(t *testing.T, repo forge.RepoID) {
	t.Helper()
	gs, err := f.Forge.MergeGroups(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frozen, f.isFrozen = gs, true
}

// freezeGroupsEmpty makes MergeGroups answer no groups, until [flakyForge.thawGroups].
func (f *flakyForge) freezeGroupsEmpty() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frozen, f.isFrozen = nil, true
}

func (f *flakyForge) thawGroups() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frozen, f.isFrozen = nil, false
}

func (f *flakyForge) Enqueue(ctx context.Context, repo forge.RepoID, pr int, head string) (forge.QueueEntry, error) {
	f.mu.Lock()
	f.enqueues++
	needs := f.enqueueNeedsPass
	f.mu.Unlock()
	if needs {
		runs, err := f.ListCheckRuns(ctx, repo, head)
		if err != nil {
			return forge.QueueEntry{}, err
		}
		var latest *forge.CheckRun
		for i := range runs {
			if runs[i].Name == verify.CheckName && runs[i].ProducerAppID == f.FactoryAppID() {
				latest = &runs[i]
			}
		}
		if latest == nil || latest.Status != forge.CheckCompleted || latest.Conclusion != forge.ConclusionSuccess {
			return forge.QueueEntry{}, errors.New("the head's verify check is not a success yet")
		}
	}
	return f.Forge.Enqueue(ctx, repo, pr, head)
}

func (f *flakyForge) ListJobExecutions(ctx context.Context, repo forge.RepoID, sha string) ([]forge.JobExecution, error) {
	f.mu.Lock()
	f.execCalls++
	err := f.execErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.Forge.ListJobExecutions(ctx, repo, sha)
}

func (f *flakyForge) CreateCheckRun(ctx context.Context, repo forge.RepoID, in forge.CheckRunInput) (forge.CheckRun, error) {
	run, err := f.Forge.CreateCheckRun(ctx, repo, in)
	f.mu.Lock()
	hook := f.afterCreate
	f.mu.Unlock()
	if err == nil && hook != nil {
		hook(in)
	}
	return run, err
}

func (f *flakyForge) setAfterCreate(fn func(forge.CheckRunInput)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.afterCreate = fn
}

func (f *flakyForge) Commits(ctx context.Context, repo forge.RepoID, base, head string) ([]forge.Commit, error) {
	f.mu.Lock()
	short := f.shortHead[head]
	f.mu.Unlock()
	if short {
		return nil, forge.ErrIncomplete
	}
	return f.Forge.Commits(ctx, repo, base, head)
}

// fakeReviews supplies signed approvals of every reviewer role of the policy.
type fakeReviews struct {
	mu   sync.Mutex
	none bool
	now  func() time.Time
}

func keyPair(seed string) (ed25519.PublicKey, ed25519.PrivateKey) {
	sum := sha256.Sum256([]byte(seed))
	priv := ed25519.NewKeyFromSeed(sum[:])
	return ed25519.PublicKey(priv[32:]), priv
}

func (f *fakeReviews) ReviewInputs(_ context.Context, req verify.ReviewRequest) (verify.ReviewInputs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.none {
		return verify.ReviewInputs{}, verify.ErrNoReviews
	}
	snap := review.Snapshot{Manifests: map[string]review.Manifest{}, CoderSessions: []string{"coder-1"}, StateVersion: "sv-1", Complete: true}
	keys := review.Keys{}
	items := []review.Item{{Kind: review.KindSpec, Digest: "sha256:s"}}
	for _, c := range req.Changed {
		switch c.Status {
		case forge.FileRemoved:
			items = append(items, review.Item{Kind: review.KindDiff, Path: c.Path, Side: review.SideBase, Digest: "sha256:b"})
		case forge.FileRenamed, forge.FileCopied:
			items = append(items,
				review.Item{Kind: review.KindDiff, Path: c.Path, Side: review.SideHead, Digest: "sha256:h"},
				review.Item{Kind: review.KindDiff, Path: c.OldPath, Side: review.SideBase, Digest: "sha256:b"})
		case forge.FileStatusUnknown, forge.FileAdded, forge.FileModified, forge.FileModeChanged:
			items = append(items, review.Item{Kind: review.KindDiff, Path: c.Path, Digest: "sha256:d"})
		}
	}
	snap.Rounds = []review.Round{{ID: "r1", Seq: 1, HeadSHA: req.Target.HeadSHA, State: review.RoundDispatched}}
	for _, rq := range req.Policy.Reviewers {
		snap.Rounds[0].Roles = append(snap.Rounds[0].Roles, rq.Role)
	}
	for i, rq := range req.Policy.Reviewers {
		session := rq.Role + "-s"
		keyID := "k-" + session
		pub, priv := keyPair(keyID)
		keys[keyID] = review.Key{Pub: pub, Session: session, Kind: review.KeyReviewer}
		m := review.Manifest{HeadSHA: req.Target.HeadSHA, Items: items}
		id := fmt.Sprintf("a%d", i+1)
		snap.Manifests[id] = m
		as := review.Assignment{
			ID: id, Forge: req.Target.Forge, Repo: req.Target.Repo, PR: req.Target.PR, HeadSHA: req.Target.HeadSHA, RoundID: "r1",
			Role: rq.Role, Profile: "profile", ManifestDigest: m.Digest(), Purpose: review.PurposeReview, Session: session, RoundSeq: 1,
		}
		snap.Assignments = append(snap.Assignments, as)
		a := review.Attestation{
			AssignmentID: id, AssignmentDigest: as.Digest(), Verdict: review.VerdictApprove, At: f.now().Add(-10 * time.Minute), KeyID: keyID,
		}
		if req.Policy.SecuritySignoffRequired && rq.Role == req.Policy.SecurityReviewer {
			a.SensitiveSignoff = req.Policy.SensitivePaths
		}
		a.Signature = ed25519.Sign(priv, a.SigningPayload())
		snap.Attestations = append(snap.Attestations, a)
	}
	return verify.ReviewInputs{
		Snapshot: snap, Keys: keys,
		Config: review.Config{ReviewRounds: 3, VerifyAttempts: 3, VerifyTimeout: 24 * time.Hour, SizeGateID: shape.GateReviewBudget, PRReviewer: "pr-reviewer"},
	}, nil
}

// ---- the rig ----

type rig struct {
	t         *testing.T
	subjMu    sync.Mutex
	subjLocks map[string]*sync.Mutex
	clock     *storetest.Clock
	st        store.Store
	fg        *fake.Forge
	flaky     *flakyForge
	repo      forge.RepoID
	v         *verify.Verifier
	pol       *fakePolicy
	plans     *fakePlans
	props     *fakeProposals
	reviews   *fakeReviews
	halt      *fakeHalt
	inst      *fakeInstall
	rec       *recorder
	router    *loop.Router
	denials   *audit.Log

	alice, bob, carol, dave forge.Actor

	main    map[string]string
	mainSHA string
	changes map[int]map[string]string // the files each pull request changes
	branch  int
	work    atomic.Int64
	noGate  bool     // queue leaves the gates unrun
	msg     string   // the commit message of a factory pull request, when set
	gates   []string // the baseline verify gates, default secret-scan
	rules   *flakyRules
}

type rigOpts struct {
	rules       func(*forge.BranchRules)
	unaudited   bool
	files       map[string]string
	noRouter    bool
	skipRepoRow bool
	watchFrom   bool     // the factory started at the rig's first instant
	extraRepos  []string // repositories the revocation task sweeps after the rig's own
	advisory    []string // verify.advisoryRepos: "self" is the rig's own repository
	logger      *slog.Logger
}

func goodRulesFor(appID string) forge.BranchRules {
	return forge.BranchRules{
		RequiredChecks:     []forge.RequiredCheck{{Context: verify.CheckName, AppID: appID}},
		MergeQueueRequired: true, MergeMethod: forge.MergeMethodMerge, MergeGrouping: forge.MergeGroupingAllGreen,
		EnforceAdmins: true, Enforcement: forge.EnforcementActive, Complete: true,
	}
}

func newRig(t *testing.T, mk storeMaker, mod ...func(*rigOpts)) *rig {
	t.Helper()
	o := rigOpts{}
	for _, m := range mod {
		m(&o)
	}
	ctx := t.Context()
	clock := storetest.NewClock()
	now := func() time.Time { return clock.Now().UTC() }
	var watchFrom time.Time
	if o.watchFrom {
		watchFrom = clock.Now()
	}
	r := &rig{t: t, clock: clock, st: mk(t, clock.Now), changes: map[int]map[string]string{}}
	r.fg = fake.New(now)
	r.flaky = &flakyForge{Forge: r.fg, shortHead: map[string]bool{}}
	r.rules = &flakyRules{inner: r.fg}
	var err error
	if r.repo, err = r.fg.AddRepo(ctx, "app", false); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct {
		dst   *forge.Actor
		login string
	}{{&r.alice, "alice"}, {&r.bob, "bob"}, {&r.carol, "carol"}, {&r.dave, "dave"}} {
		if *a.dst, err = r.fg.AddActor(ctx, a.login, forge.ActorUser); err != nil {
			t.Fatal(err)
		}
		if err = r.fg.SetRepoPermission(ctx, r.repo, a.dst.ID, forge.PermWrite); err != nil {
			t.Fatal(err)
		}
	}
	r.main = map[string]string{
		".factory.yaml": rootYAML, "CODEOWNERS": ownersFile, "README.md": "hello\n", "svc/a/main.go": "package a\n", "svc/b/main.go": "package b\n",
	}
	maps.Copy(r.main, o.files)
	r.mainSHA = r.commit(nil, r.main, "base")
	r.setRef("refs/heads/main", r.mainSHA)

	rules := goodRulesFor(r.fg.FactoryAppID())
	rules.RequiredChecks = append(rules.RequiredChecks, forge.RequiredCheck{Context: "ci", AppID: "15368"})
	if o.rules != nil {
		o.rules(&rules)
	}
	logger := o.logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var advisory []forge.RepoID
	for _, a := range o.advisory {
		if a == "self" {
			a = string(r.repo)
		}
		advisory = append(advisory, forge.RepoID(a))
	}
	if err = r.fg.SetBranchRules(ctx, r.repo, "main", rules); err != nil {
		t.Fatal(err)
	}
	r.pol = &fakePolicy{}
	r.setPolicy(r.mainSHA)
	if !o.skipRepoRow {
		r.putPolicyRow(r.mainSHA)
	}
	r.plans = &fakePlans{by: map[int]planInfo{}}
	r.props = &fakeProposals{nodes: map[string]bool{}}
	r.reviews = &fakeReviews{now: now}
	r.halt = &fakeHalt{}
	r.inst = &fakeInstall{rev: installRev}
	r.rec = &recorder{}
	r.denials, err = audit.New(r.st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	r.v, err = verify.New(verify.Deps{
		Store: r.st, Forge: r.flaky, Rules: r.rules, Policy: r.pol, Install: r.inst, Plans: r.plans, Proposals: r.props, Reviews: r.reviews,
		Identities: r.fg, Denials: r.denials, Halt: r.halt, Repos: repoList(r.repo, o.extraRepos), MergeObservers: []verify.MergeObserver{r.rec},
		RunObservers: []verify.RunObserver{r.rec}, Clock: now, Logger: logger,
	}, verify.Config{
		Forge: forgeName, FactoryAppID: r.fg.FactoryAppID(), FactoryActorID: "wl-factory", TemplateVersion: buildVer,
		RulesAudited: !o.unaudited, AdvisoryRepos: advisory, WatchFrom: watchFrom, Authz: authz.Config{Forge: forgeName, InstallID: installID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !o.noRouter {
		az, aerr := authz.New(authz.Config{Forge: forgeName, InstallID: installID}, codeowners.NewRoleSource(nil, r.fg), r.denials, now)
		if aerr != nil {
			t.Fatal(aerr)
		}
		r.router, err = loop.NewRouter(loop.RouterDeps{
			Authz: az, Reader: r.fg, Now: now, Logger: slog.New(slog.DiscardHandler), ChangeVerbs: r.v.Verbs(),
		}, loop.RouterConfig{
			Forge:        forgeName,
			PerPrincipal: loop.Limit{Burst: 1000, Every: time.Second}, PerRepo: loop.Limit{Burst: 1000, Every: time.Second},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *rig) commit(parents []string, files map[string]string, msg string) string {
	r.t.Helper()
	var es []gittree.Entry
	for p, d := range files {
		es = append(es, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(d)})
	}
	sha, err := r.fg.CommitTree(r.t.Context(), r.repo, parents, msg, es)
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

func (r *rig) setRef(ref, sha string) {
	r.t.Helper()
	if err := r.fg.SetRef(r.t.Context(), r.repo, ref, sha); err != nil {
		r.t.Fatal(err)
	}
}

// setPolicy compiles the contracts and CODEOWNERS at the commit as the active policy under revision rev.
func (r *rig) setPolicy(rev string) {
	r.t.Helper()
	ctx := r.t.Context()
	parser, err := contract.NewParser()
	if err != nil {
		r.t.Fatal(err)
	}
	fsys, err := r.fg.Tree(ctx, r.repo, r.mainSHA)
	if err != nil {
		r.t.Fatal(err)
	}
	set, err := contract.Load(ctx, fsys, parser, r.mainSHA)
	if err != nil {
		r.t.Fatal(err)
	}
	names := r.gates
	if len(names) == 0 {
		names = []string{"secret-scan"}
	}
	var verifyGates []contract.Gate
	for _, n := range names {
		ref := contract.GateRef{ProducerID: forgeName + "-app:1", WorkflowID: contract.WorkflowID(string(r.repo) + "/" + wfPath), WorkflowRevision: wfRevision, CheckID: n}
		verifyGates = append(verifyGates, contract.Gate{Name: n, GateRef: ref, Mandatory: true})
	}
	pol, err := contract.Compile(set, contract.Baseline{
		Verify:    verifyGates,
		Union:     []contract.Gate{{Name: "smoke", GateRef: contract.GateRef{ProducerID: forgeName + "-app:1", WorkflowID: contract.WorkflowID(string(r.repo) + "/" + wfPath), WorkflowRevision: wfRevision, CheckID: "smoke"}, Mandatory: true}},
		Reviewers: []string{"pr-reviewer", "security-reviewer"}, SecurityReviewer: "security-reviewer", PRReviewer: "pr-reviewer",
		Protected:       []string{".github/workflows/**", ".github/actions/**", ".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"},
		InstallRevision: installRev,
	}, contract.Defaults{SwitchStaleDays: 45, SwitchAbandonedDays: 90, ReviewBudgetLines: 400, TrainCadenceMinutes: 1440})
	if err != nil {
		r.t.Fatal(err)
	}
	owners, err := codeowners.Load(ctx, r.fg, r.repo, r.mainSHA)
	if err != nil {
		r.t.Fatal(err)
	}
	r.pol.mu.Lock()
	r.pol.active = &activation.Active{Revision: rev, Generation: 1, Policy: pol, Owners: owners}
	r.pol.mu.Unlock()
}

// putPolicyRow writes the activation's repo row, the row an intent reads for share.
func (r *rig) putPolicyRow(rev string) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		cur, gerr := tx.Get(ctx, store.KindRepo, string(r.repo))
		row := store.Row{Kind: store.KindRepo, ID: string(r.repo), Repo: string(r.repo), CurrentRevision: rev, SchemaVersion: 1, Payload: []byte(`{"v":1}`)}
		if errors.Is(gerr, store.ErrNotFound) {
			_, perr := tx.Put(ctx, row, 0, "")
			return perr
		}
		if gerr != nil {
			return gerr
		}
		_, perr := tx.Put(ctx, row, cur.Version, cur.CurrentRevision)
		return perr
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// advancePolicy moves the active policy to another revision, as an activation would.
func (r *rig) advancePolicy() {
	r.t.Helper()
	rev := strings.Repeat("f", 40)
	if r.pol.active.Revision == rev {
		rev = strings.Repeat("9", 40)
	}
	r.setPolicy(rev)
	r.putPolicyRow(rev)
}

// addPR opens a pull request that changes files on top of main. A factory PR carries the Assisted-by trailer.
func (r *rig) addPR(author forge.Actor, changes map[string]string, factory bool) int {
	r.t.Helper()
	r.branch++
	tree := maps.Clone(r.main)
	maps.Copy(tree, changes)
	msg := "change"
	if factory {
		msg = "change\n\nAssisted-by: test-agent"
		if r.msg != "" {
			msg = r.msg
		}
	}
	sha := r.commit([]string{r.mainSHA}, tree, msg)
	ref := "refs/heads/work-" + strconv.Itoa(r.branch)
	if factory {
		ref = "refs/heads/" + specplan.BranchName("issue-12", "t"+strconv.Itoa(r.branch))
	}
	r.setRef(ref, sha)
	pr, err := r.fg.AddPullRequest(r.t.Context(), r.repo, author, r.repo, ref, "main")
	if err != nil {
		r.t.Fatal(err)
	}
	r.changes[pr.Number] = changes
	if factory {
		r.registerPlan(pr.Number, "t"+strconv.Itoa(r.branch))
	}
	return pr.Number
}

// registerPlan makes the pull request a factory pull request of a task plan.
func (r *rig) registerPlan(pr int, planPR string) {
	r.t.Helper()
	plan := &specplan.Plan{
		Kind: specplan.KindTask, Key: "issue-12", Issue: 12, Spec: []specplan.SpecItem{{ID: "s1", Text: "do it"}},
		PRs:      []specplan.PR{{ID: planPR, Title: "change", SpecItems: []string{"s1"}}},
		Complete: true,
	}
	r.plans.mu.Lock()
	defer r.plans.mu.Unlock()
	r.plans.by[pr] = planInfo{pr: planPR, view: intake.PlanView{
		Node: "I_node12", Number: 12, State: "planned", Key: "issue-12", Kind: intake.TypeTask, Revision: "plan-rev-1", Plan: plan,
		Bindings: []intake.Binding{{PR: planPR, Change: "n", Number: pr}}, Standing: true,
	}}
}

// queue enqueues the pull requests and forms one merge group whose candidates are cumulative, then lets every gate pass.
func (r *rig) queue(prs ...int) forge.MergeGroup {
	r.t.Helper()
	ctx := r.t.Context()
	var trees [][]gittree.Entry
	acc := maps.Clone(r.main)
	for _, n := range prs {
		pr, err := r.fg.GetPullRequest(ctx, r.repo, n)
		if err != nil {
			r.t.Fatal(err)
		}
		if _, err = r.fg.Enqueue(ctx, r.repo, n, pr.HeadSHA); err != nil {
			r.t.Fatal(err)
		}
		maps.Copy(acc, r.changes[n])
		var es []gittree.Entry
		for p, d := range acc {
			es = append(es, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(d)})
		}
		trees = append(trees, es)
	}
	g, err := r.fg.FormGroup(ctx, r.repo, prs, trees)
	if err != nil {
		r.t.Fatal(err)
	}
	if !r.noGate {
		for _, m := range g.Members {
			r.passGate(m.CandidateSHA, "secret-scan")
		}
	}
	return g
}

func (r *rig) passGate(candidate string, checks ...string) {
	r.t.Helper()
	for _, c := range checks {
		r.addExec(candidate, c, forge.ConclusionSuccess)
	}
}

func (r *rig) addExec(candidate, check string, conclusion forge.CheckConclusion) {
	r.t.Helper()
	r.addExecAttempt(candidate, check, "1", conclusion)
}

// addExecAttempt records an execution of the job at an attempt. A later attempt supersedes an earlier one.
func (r *rig) addExecAttempt(candidate, check, attempt string, conclusion forge.CheckConclusion) {
	r.t.Helper()
	done := r.clock.Now().Add(time.Minute)
	if conclusion == forge.ConclusionNone {
		done = time.Time{}
	}
	err := r.fg.AddJobExecution(r.t.Context(), forge.JobExecution{
		Repo: r.repo, CandidateSHA: candidate, Event: "merge_group", ProducerAppID: "1", WorkflowRepo: r.repo, WorkflowPath: wfPath,
		WorkflowCommit: wfRevision, JobKey: check, RunID: "run-" + candidate[:6], RunAttempt: attempt, JobID: "job-" + check + candidate[:6] + attempt,
		Started: r.clock.Now(), Completed: done, Conclusion: conclusion, Provenance: forge.ProvenanceComplete,
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// passCI makes the other required check succeed on the candidate, as its pinned App.
func (r *rig) passCI(candidate string) {
	r.t.Helper()
	_, err := r.fg.AddCheckRun(r.t.Context(), forge.CheckRun{
		Repo: r.repo, HeadSHA: candidate, Name: "ci", ProducerAppID: "15368", Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess,
		Started: r.clock.Now(), Completed: r.clock.Now(),
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// ---- driving ----

func (r *rig) run(fn func(context.Context, store.Txn) error, err error) error {
	r.t.Helper()
	if err != nil || fn == nil {
		return err
	}
	return r.st.Tx(r.t.Context(), fn)
}

func (r *rig) repoPass() error {
	r.t.Helper()
	fn, err := r.v.RereadRepo(r.t.Context(), r.repo)
	return r.run(fn, err)
}

func (r *rig) reread(pr int) error {
	r.t.Helper()
	fn, err := r.v.RereadPullRequest(r.t.Context(), r.repo, pr)
	return r.run(fn, err)
}

// loopReread and loopRepoPass run a re-read the way the loop does: at most one at a time per subject (one outstanding
// work item per subject, fenced by the lease; NFR-5). Comment routes are their own subjects and stay concurrent.
func (r *rig) loopReread(pr int) error {
	r.t.Helper()
	return r.asSubject("pr/n"+strconv.Itoa(pr), func() error { return r.reread(pr) })
}

func (r *rig) loopRepoPass() error {
	r.t.Helper()
	return r.asSubject("verify/repo", r.repoPass)
}

// asSubject runs fn while holding the subject's lock.
func (r *rig) asSubject(key string, fn func() error) error {
	r.t.Helper()
	r.subjMu.Lock()
	if r.subjLocks == nil {
		r.subjLocks = map[string]*sync.Mutex{}
	}
	mu, ok := r.subjLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		r.subjLocks[key] = mu
	}
	r.subjMu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	return fn()
}

// tick is one round of the loop: the repository pass, then each pull request in the given order.
func (r *rig) tick(prs ...int) {
	r.t.Helper()
	r.clock.Advance(time.Second)
	if err := r.repoPass(); err != nil {
		r.t.Fatalf("repository pass: %v", err)
	}
	for _, n := range prs {
		if err := r.reread(n); err != nil {
			r.t.Fatalf("re-read of pull request %d: %v", n, err)
		}
	}
}

// ticks runs n rounds.
func (r *rig) ticks(n int, prs ...int) {
	r.t.Helper()
	for range n {
		r.tick(prs...)
	}
}

// ---- reading ----

// runs returns the factory's verify check runs on the sha, oldest first.
func (r *rig) runs(sha string) []forge.CheckRun {
	r.t.Helper()
	all, err := r.fg.ListCheckRuns(r.t.Context(), r.repo, sha)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []forge.CheckRun
	for i := range all {
		if all[i].Name == verify.CheckName && all[i].ProducerAppID == r.fg.FactoryAppID() {
			out = append(out, all[i])
		}
	}
	return out
}

func (r *rig) successes(sha string) int {
	n := 0
	runs := r.runs(sha)
	for i := range runs {
		if runs[i].Conclusion == forge.ConclusionSuccess {
			n++
		}
	}
	return n
}

// latest is the newest verify check run on sha, or the zero run.
func (r *rig) latest(sha string) forge.CheckRun {
	rs := r.runs(sha)
	if len(rs) == 0 {
		return forge.CheckRun{}
	}
	return rs[len(rs)-1]
}

func (r *rig) prRow(pr int) (store.Row, bool) {
	r.t.Helper()
	var row store.Row
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindVerify, string(r.repo)+"/n"+strconv.Itoa(pr))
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

// candidateState is the state of the candidate in the pull request's row.
func (r *rig) candidateState(pr int, sha string) string {
	r.t.Helper()
	row, ok := r.prRow(pr)
	if !ok {
		return ""
	}
	var st struct {
		Candidates []struct {
			SHA   string `json:"sha"`
			State string `json:"state"`
		} `json:"candidates"`
	}
	if err := jsonUnmarshal(row.Payload, &st); err != nil {
		r.t.Fatal(err)
	}
	for _, c := range st.Candidates {
		if c.SHA == sha {
			return c.State
		}
	}
	return ""
}

func (r *rig) labels(pr int) []string {
	r.t.Helper()
	i, err := r.fg.GetIssue(r.t.Context(), r.repo, pr)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, l := range i.Labels {
		if strings.HasPrefix(l, verify.LabelPrefix) {
			out = append(out, strings.TrimPrefix(l, verify.LabelPrefix))
		}
	}
	return out
}

// entries returns the decision chain.
func (r *rig) entries() []audit.Entry {
	r.t.Helper()
	es, err := r.st.Decisions().Read(r.t.Context(), 1, 10000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}

func (r *rig) auditCount(target string) int {
	n := 0
	es := r.entries()
	for i := range es {
		if es[i].Target == target {
			n++
		}
	}
	return n
}

func (r *rig) denialReasons() []string {
	r.t.Helper()
	es, err := r.st.Denials().Read(r.t.Context(), 1, 10000)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for i := range es {
		if es[i].Decision != nil && es[i].Decision.Verdict == audit.VerdictDenied {
			out = append(out, es[i].Decision.Reason)
		}
	}
	return out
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
	n := r.work.Add(1)
	fn, code, err := r.router.Route(r.t.Context(), c, string(r.repo), "work-"+c.ID+"-"+strconv.FormatInt(n, 10))
	if err != nil || fn == nil {
		return code, err
	}
	return "", r.st.Tx(r.t.Context(), fn)
}

// setBody sets the body of the pull request, which moves its content version.
func (r *rig) setBody(pr int, body string) {
	r.t.Helper()
	if err := r.fg.EditIssue(r.t.Context(), r.repo, pr, body); err != nil {
		r.t.Fatal(err)
	}
}

const declaration = "intro\n\n## Impact\nwhat changes\n\n## Recovery\nrevert it\n"

// approve posts an owner's approval for the verb and revision on the pull request and routes it.
func (r *rig) approve(pr int, who forge.Actor, verb, rev string) error {
	r.t.Helper()
	_, err := r.say(pr, who, "/lightsout "+verb+" "+rev)
	return err
}

// targetsOf returns the approval targets the pull request needs now.
func (r *rig) targetsOf(pr int) []tgt {
	r.t.Helper()
	ts, err := r.v.RequiredApprovals(r.t.Context(), r.repo, pr)
	if err != nil {
		r.t.Fatal(err)
	}
	out := make([]tgt, len(ts))
	for i := range ts {
		out[i] = tgt{Operation: ts[i].Operation, Revision: ts[i].Revision, Paths: ts[i].Paths}
	}
	return out
}

// tgt is the part of an approval target a command names.
type tgt struct {
	Operation authz.Operation
	Revision  string
	Paths     []string
}

// lightsOnRules are rules whose bypass list the factory cannot see: every merge needs a lights-on approval (#25).
func lightsOnRules(r *forge.BranchRules) {
	r.BypassUnknown, r.BypassOther, r.EnforceAdmins = true, true, false
}

// repoList is the repositories a rig's verifier sweeps: its own, then extra.
func repoList(own forge.RepoID, extra []string) repos {
	return append(repos{string(own)}, extra...)
}
