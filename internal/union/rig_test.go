// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
	"github.com/elliott-davis/lightsout/internal/union"
	"github.com/elliott-davis/lightsout/internal/verify"
)

const forgeName = "github"

// sha returns a 40-digit hex commit that is distinct for each n.
func sha(n int) string { return strings.Repeat(strconv.FormatInt(int64(n%16), 16), 40) }

func digest(n int) string { return "sha256:" + strings.Repeat(strconv.FormatInt(int64(n%16), 16), 64) }

const (
	flagsPath = "src/flagd/flags.flagd.json"
	offBool   = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}`
	onBool    = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`
)

func flagdDoc(flags map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(flags)) {
		parts = append(parts, `"`+k+`":`+flags[k])
	}
	return `{"$schema":"https://flagd.dev/schema/v0/flags.json","flags":{` + strings.Join(parts, ",") + `}}`
}

func mkTree(t *testing.T, flags map[string]string) fs.FS {
	t.Helper()
	tree, err := gittree.New([]gittree.Entry{{Path: flagsPath, Mode: gittree.ModeBlob, Data: []byte(flagdDoc(flags))}}, gittree.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func mkTreeFiles(t *testing.T, files map[string]string) fs.FS {
	t.Helper()
	var entries []gittree.Entry
	for _, p := range slices.Sorted(maps.Keys(files)) {
		entries = append(entries, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(files[p])})
	}
	tree, err := gittree.New(entries, gittree.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// ---- fakes ----

// acceptedKey is the place a qualification answers for: Acceptance answers by repository and number.
type acceptedKey struct {
	repo   forge.RepoID
	number int
}

type fakeAccepted struct {
	mu sync.Mutex
	// repo is where set writes.
	repo forge.RepoID
	by   map[acceptedKey]acceptance.Qualification
}

func (f *fakeAccepted) Qualification(_ context.Context, repo forge.RepoID, number int) (acceptance.Qualification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, ok := f.by[acceptedKey{repo, number}]
	if !ok {
		return acceptance.Qualification{Reason: acceptance.QualNotPassed}, nil
	}
	return q, nil
}

// set writes the answer at the rig's repository.
func (f *fakeAccepted) set(number int, q acceptance.Qualification) { f.setAt(f.repo, number, q) }

// setAt writes the answer at another place.
func (f *fakeAccepted) setAt(repo forge.RepoID, number int, q acceptance.Qualification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.by[acceptedKey{repo, number}] = q
}

type fakePlans struct {
	mu      sync.Mutex
	repo    forge.RepoID
	keys    map[string]string
	numbers map[string]int
	// repos overrides the repository a feature's plan names (a feature transferred elsewhere).
	repos map[string]forge.RepoID
}

func (f *fakePlans) Plan(_ context.Context, node string) (intake.PlanView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	repo := f.repo
	if o, ok := f.repos[node]; ok {
		repo = o
	}
	return intake.PlanView{Node: node, Repo: repo, Number: f.numbers[node], Kind: intake.TypeFeature, Key: f.keys[node]}, nil
}

type fakeCands struct {
	mu    sync.Mutex
	reqs  []union.CandidateRequest
	cand  union.Candidate
	err   error
	calls atomic.Int64
	// fn, when set, answers each request: it honors Contains, Excludes and At as the port's contract says.
	fn func(union.CandidateRequest) (union.Candidate, error)
}

func (f *fakeCands) TrainCandidate(_ context.Context, req union.CandidateRequest) (union.Candidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls.Add(1)
	f.reqs = append(f.reqs, req)
	if f.fn != nil {
		return f.fn(req)
	}
	return f.cand, f.err
}

// answer makes the fake answer each request with fn.
func (f *fakeCands) answer(fn func(union.CandidateRequest) (union.Candidate, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fn = fn
}

// requests are the requests made so far.
func (f *fakeCands) requests() []union.CandidateRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *fakeCands) set(c union.Candidate, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cand, f.err = c, err
}

func (f *fakeCands) last() union.CandidateRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

// fakeAncestry says every commit contains every other unless it is told otherwise.
type fakeAncestry struct {
	mu   sync.Mutex
	deny map[[2]string]bool
	err  error
	// onContains, when set, runs after each answer, outside the lock, so it may touch the store.
	onContains func(ancestor, descendant string)
}

func (f *fakeAncestry) Contains(_ context.Context, _ forge.RepoID, ancestor, descendant string) (bool, error) {
	f.mu.Lock()
	err, ok, hook := f.err, !f.deny[[2]string{ancestor, descendant}], f.onContains
	f.mu.Unlock()
	if hook != nil {
		hook(ancestor, descendant)
	}
	if err != nil {
		return false, err
	}
	return ok, nil
}

// hookContains makes fn run on every Contains call.
func (f *fakeAncestry) hookContains(fn func(ancestor, descendant string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onContains = fn
}

func (f *fakeAncestry) denyPair(ancestor, descendant string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deny[[2]string{ancestor, descendant}] = true
}

// allowPair undoes a denyPair: the ancestor is contained again.
func (f *fakeAncestry) allowPair(ancestor, descendant string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.deny, [2]string{ancestor, descendant})
}

type fakePolicies struct {
	mu   sync.Mutex
	view union.PolicyView
	err  error
	// calls counts reads.
	calls atomic.Int64
}

func (f *fakePolicies) UnionPolicy(context.Context, forge.RepoID) (union.PolicyView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls.Add(1)
	return f.view, f.err
}

func (f *fakePolicies) set(v union.PolicyView) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.view = v
}

type fakeCadence struct {
	mu sync.Mutex
	d  time.Duration
}

func (f *fakeCadence) TrainCadence(context.Context, forge.RepoID) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.d, nil
}

func (f *fakeCadence) set(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.d = d
}

type fakeTrees struct {
	mu    sync.Mutex
	trees map[string]fs.FS
	err   error
	// failSHA are the commits whose tree cannot be read.
	failSHA map[string]error
}

func (f *fakeTrees) Tree(_ context.Context, _ forge.RepoID, sha string) (fs.FS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if err, ok := f.failSHA[sha]; ok {
		return nil, err
	}
	if t, ok := f.trees[sha]; ok {
		return t, nil
	}
	return nil, errors.New("no such commit")
}

// failAt makes the tree of the commit unreadable (nil restores it).
func (f *fakeTrees) failAt(sha string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSHA == nil {
		f.failSHA = map[string]error{}
	}
	if err == nil {
		delete(f.failSHA, sha)
		return
	}
	f.failSHA[sha] = err
}

func (f *fakeTrees) set(sha string, tree fs.FS) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trees[sha] = tree
}

type fakeVerifier struct {
	mu   sync.Mutex
	deny bool
	err  error
	// denyDigest is one artifact digest that is not verified.
	denyDigest string
}

func (f *fakeVerifier) VerifyArtifact(_ context.Context, c candidate.ArtifactClaim) (candidate.Provenance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return candidate.Provenance{}, f.err
	}
	if f.deny || (f.denyDigest != "" && c.Digest == f.denyDigest) {
		return candidate.Provenance{}, candidate.ErrUnverifiedArtifact
	}
	return candidate.Provenance{ArtifactClaim: c, Builder: "ci-builder", Evidence: "attestation-1"}, nil
}

type fakeDispatcher struct {
	mu   sync.Mutex
	jobs []union.Job
	err  error
}

func (f *fakeDispatcher) Dispatch(_ context.Context, j union.Job) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, j)
	return f.err
}

func (f *fakeDispatcher) all() []union.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs)
}

// unique is the distinct keys: what an idempotent dispatcher would have started.
func (f *fakeDispatcher) unique() []union.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []union.Job
	for i := range f.jobs {
		j := &f.jobs[i]
		if !slices.ContainsFunc(out, func(o union.Job) bool { return o.Key == j.Key }) {
			out = append(out, *j)
		}
	}
	return out
}

// fakeResults answers each job with what fn says. nil fn: nothing yet.
type fakeResults struct {
	mu    sync.Mutex
	fn    func(union.Job) (union.Execution, bool)
	reads []union.Job
}

func (f *fakeResults) Result(_ context.Context, j union.Job) (union.Execution, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, j)
	if f.fn == nil {
		return union.Execution{}, false, nil
	}
	ex, ok := f.fn(j)
	return ex, ok, nil
}

func (f *fakeResults) set(fn func(union.Job) (union.Execution, bool)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fn = fn
}

func (f *fakeResults) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reads)
}

type fakeHalt struct{ halted atomic.Bool }

func (h *fakeHalt) HaltedNow(context.Context) (bool, error) { return h.halted.Load(), nil }

type fakeCosts struct {
	mu    sync.Mutex
	calls []cost.Attribution
	jobs  [][]forge.JobExecution
}

func (f *fakeCosts) RecordCIJobs(_ context.Context, a cost.Attribution, jobs []forge.JobExecution) (cost.Recorded, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, a)
	f.jobs = append(f.jobs, jobs)
	return cost.Recorded{New: len(jobs)}, nil
}

func (f *fakeCosts) Train(context.Context, string) (runrecord.Totals, error) {
	return runrecord.Totals{All: runrecord.Usage{CISeconds: 90}, Records: 3}, nil
}

type fakePager struct {
	mu    sync.Mutex
	pages []union.Page
	// tried are the pages asked for, those that failed included.
	tried []union.Page
	// err, when set, fails every page without recording it.
	err error
}

func (f *fakePager) Page(_ context.Context, p union.Page) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tried = append(f.tried, p)
	if f.err != nil {
		return f.err
	}
	f.pages = append(f.pages, p)
	return nil
}

func (f *fakePager) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// lineStopPages are the pages that told the owner the line stopped.
func (f *fakePager) lineStopPages() []union.Page {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []union.Page
	for _, p := range f.pages {
		if p.Reason == union.ReasonLineStop {
			out = append(out, p)
		}
	}
	return out
}

// fakeChanges answers the commits between two commits with a scripted list.
type fakeChanges struct {
	mu    sync.Mutex
	list  []union.Change
	err   error
	calls [][2]string
}

func (f *fakeChanges) MergedBetween(_ context.Context, _ forge.RepoID, base, head string) ([]union.Change, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, [2]string{base, head})
	return slices.Clone(f.list), f.err
}

func (f *fakeChanges) set(list []union.Change, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list, f.err = slices.Clone(list), err
}

// fakeInverses is the inverse port with a script per attempt: what Status says. Submit always starts an attempt pending.
type fakeInverses struct {
	mu      sync.Mutex
	script  map[int]union.InverseStatus
	submits []union.InverseRequest
	reads   []union.InverseRequest
	// statusFn, when set, answers Status for any request. submitFn does the same for Submit.
	statusFn func(union.InverseRequest) (union.InverseStatus, error)
	submitFn func(union.InverseRequest) (union.InverseStatus, error)
}

func (f *fakeInverses) Submit(_ context.Context, req union.InverseRequest) (union.InverseStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submits = append(f.submits, req)
	if f.submitFn != nil {
		return f.submitFn(req)
	}
	return union.InverseStatus{Attempt: req.Attempt, State: union.InversePending}, nil
}

// answerStatus makes Status answer every request with fn.
func (f *fakeInverses) answerStatus(fn func(union.InverseRequest) (union.InverseStatus, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusFn = fn
}

// answerSubmit makes Submit answer every request with fn.
func (f *fakeInverses) answerSubmit(fn func(union.InverseRequest) (union.InverseStatus, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitFn = fn
}

func (f *fakeInverses) Status(_ context.Context, req union.InverseRequest) (union.InverseStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, req)
	if f.statusFn != nil {
		return f.statusFn(req)
	}
	if st, ok := f.script[req.Attempt]; ok {
		return st, nil
	}
	return union.InverseStatus{Attempt: req.Attempt, State: union.InversePending}, nil
}

func (f *fakeInverses) say(attempt int, st union.InverseStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st.Attempt = attempt
	f.script[attempt] = st
}

func (f *fakeInverses) submitted() []union.InverseRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.submits)
}

func (f *fakePager) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, p := range f.pages {
		out = append(out, p.Key)
	}
	return out
}

// countingForge counts the writes to the forge.
type countingForge struct {
	*fake.Forge
	comments, adds, removes atomic.Int64
}

func (c *countingForge) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	c.comments.Add(1)
	return c.Forge.CreateComment(ctx, repo, issue, body)
}

func (c *countingForge) AddLabels(ctx context.Context, repo forge.RepoID, n int, labels ...string) error {
	c.adds.Add(1)
	return c.Forge.AddLabels(ctx, repo, n, labels...)
}

func (c *countingForge) RemoveLabel(ctx context.Context, repo forge.RepoID, n int, label string) error {
	c.removes.Add(1)
	return c.Forge.RemoveLabel(ctx, repo, n, label)
}

type staticRepos []string

func (s staticRepos) Repositories() []string { return s }

// counterRand is a deterministic source of randomness: the bytes count up from a seed, so each epoch it makes differs.
type counterRand struct {
	mu sync.Mutex
	n  byte
}

func newCounterRand() *counterRand { return &counterRand{} }

func (c *counterRand) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	for i := range p {
		p[i] = byte(i) + c.n
	}
	return len(p), nil
}

// ---- the rig ----

type feature struct {
	issue forge.Issue
	key   string
	run   string
	sha   string
}

type rig struct {
	t     *testing.T
	clock *storetest.Clock
	st    store.Store
	fg    *countingForge
	repo  forge.RepoID

	accepted *fakeAccepted
	plans    *fakePlans
	cands    *fakeCands
	anc      *fakeAncestry
	pol      *fakePolicies
	cad      *fakeCadence
	trees    *fakeTrees
	ver      *fakeVerifier
	disp     *fakeDispatcher
	results  *fakeResults
	halt     *fakeHalt
	costs    *fakeCosts
	pager    *fakePager
	changes  *fakeChanges
	inv      *fakeInverses
	merges   *fakeMerges
	svc      *union.Service
	logs     *bytes.Buffer
	cfg      union.Config

	feats map[string]*feature
	flags map[string]string

	expandMu  sync.Mutex
	expandPRs map[string]int
}

// mergeKey is a pull request of a repository.
type mergeKey struct {
	repo forge.RepoID
	pr   int
}

// fakeMerges is Verify's merge record, by repository and pull request number.
type fakeMerges struct {
	mu    sync.Mutex
	by    map[mergeKey]verify.MergedChange
	err   error
	calls int
}

func (f *fakeMerges) MergedChange(_ context.Context, repo forge.RepoID, n int) (verify.MergedChange, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	m, ok := f.by[mergeKey{repo, n}]
	if m.Record != nil {
		rec := *m.Record // a copy: a caller never changes what Verify holds
		m.Record = &rec
	}
	if f.err != nil {
		return verify.MergedChange{}, false, f.err
	}
	return m, ok, nil
}

func (f *fakeMerges) put(repo forge.RepoID, pr int, rec verify.MergedChange) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.by[mergeKey{repo, pr}] = rec
}

func (f *fakeMerges) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeMerges) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// expandRecordOf is the expand change's sealed record of the merge, as Verify stored it at the intent. Each distinct
// merge gets a stable pull request, and Verify's merge record of that pull request names the merge, a head of its own,
// the factory's pass, the PR's node ID (the record's change) and this record.
func (r *rig) expandRecordOf(merge string) nonswitch.Record {
	r.expandMu.Lock()
	pr, ok := r.expandPRs[merge]
	if !ok {
		pr = 100 + len(r.expandPRs)
		r.expandPRs[merge] = pr
	}
	r.expandMu.Unlock()
	sum := sha256.Sum256([]byte("head:" + merge))
	head := hex.EncodeToString(sum[:])[:40]
	base := sha256.Sum256([]byte("base:" + merge))
	change := fmt.Sprintf("expand-%d", pr)
	rec := sealed(nonswitch.Record{
		Forge: forgeName, Repo: r.repo, Change: change, PR: pr, HeadSHA: head,
		CandidateSHA: merge, BaselineSHA: hex.EncodeToString(base[:])[:40],
		Declaration: validDeclaration(change, pr, nonswitch.PhaseExpand),
		Disposition: nonswitch.Pass, Generation: 1,
	})
	r.merges.put(r.repo, pr, verify.MergedChange{
		MergeRecord: verify.MergeRecord{Head: head, Commit: merge, At: r.now(), HadPass: true}, Node: change, Record: &rec,
	})
	return rec
}

// expandFor registers Verify's record of the expand change merged as merge, and returns its pull request number: the
// number Verify chose from the contract's plan.
func (r *rig) expandFor(merge string) int { return r.expandRecordOf(merge).PR }

// editMerge changes what Verify holds of the pull request, to make a variant: another node, head, candidate, no pass or
// record, a contract-phase record, another migration. A change to the record is resealed by the caller if it must stay
// well-formed.
func (r *rig) editMerge(pr int, edit func(m *verify.MergedChange)) {
	r.t.Helper()
	r.merges.mu.Lock()
	defer r.merges.mu.Unlock()
	k := mergeKey{r.repo, pr}
	m, ok := r.merges.by[k]
	if !ok {
		r.t.Fatalf("Verify has no merge of pull request %d", pr)
	}
	if m.Record != nil {
		rec := *m.Record
		m.Record = &rec
	}
	edit(&m)
	r.merges.by[k] = m
}

// validDeclaration is a valid declaration of the migration m1 in the phase.
func validDeclaration(change string, pr int, phase nonswitch.Phase) nonswitch.Declaration {
	return nonswitch.Declaration{
		Change: change, PR: pr, Category: nonswitch.CategorySchema,
		Rationale: "adds a column; a column cannot sit behind a switch",
		Paths:     []string{"db/migrations/**"},
		Effects:   []string{"orders gains a nullable column"},
		Callers:   []string{"svc-a"}, RolloutOrder: []string{"svc-a"},
		Recovery:  nonswitch.Recovery{Kind: nonswitch.RecoveryRollback, Steps: []string{"drop the column"}},
		Migration: &nonswitch.Migration{ID: "m1", Phase: phase},
	}
}

// sealed sets the record's declaration digest and approval revision from its other fields.
func sealed(rec nonswitch.Record) nonswitch.Record {
	rec.DeclarationDigest = rec.Declaration.Digest()
	rec.ApprovalRevision = review.ApprovalManifest{
		Forge: rec.Forge, Repo: string(rec.Repo), PR: rec.PR, Generation: rec.Generation, HeadSHA: rec.HeadSHA,
		ImpactRevision: rec.ImpactRevision, RecoveryRevision: rec.RecoveryRevision, Callers: rec.Declaration.Callers,
		RolloutOrder: rec.Declaration.RolloutOrder,
	}.Digest()
	return rec
}

// contractFor is a valid contract-phase declaration of the migration m1 for the change, in a pull request of its own.
func contractFor(change string) nonswitch.Declaration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(change))
	return validDeclaration(change, 5000+int(h.Sum32()%1000), nonswitch.PhaseContract)
}

// assign assigns the change a contract train after the merge, whose expand record Verify recorded.
func (r *rig) assign(ctx context.Context, change, merge string) (string, error) {
	a, err := r.svc.AssignContractTrain(ctx, r.repo, contractFor(change), r.expandFor(merge))
	return a.Train, err
}

func (r *rig) now() time.Time { return r.clock.Now().UTC() }

type rigOpts struct {
	mut     func(*union.Deps)
	cfg     func(*union.Config)
	noCosts bool
	store   func(t *testing.T, clock func() time.Time) store.Store
}

func baseFlags() map[string]string {
	return map[string]string{"featA": offBool, "featB": offBool, "prereq": offBool}
}

func unionGate(check, rev string, mandatory bool) contract.Obligation {
	return unionGateBy("app-1", check, rev, mandatory)
}

// unionGateBy is [unionGate] for a gate of another producer: the same workflow and check, another key (SEC-11).
func unionGateBy(producer, check, rev string, mandatory bool) contract.Obligation {
	return contract.Obligation{Gate: contract.Gate{
		GateRef: contract.GateRef{ProducerID: producer, WorkflowID: "wf/ci.yml", WorkflowRevision: rev, CheckID: check}, Mandatory: mandatory,
	}}
}

func policyView(rev, inst string, gates ...contract.Obligation) union.PolicyView {
	return union.PolicyView{Revision: rev, InstallRevision: inst, Effective: &contract.Effective{Revision: rev, InstallRevision: inst, UnionGates: gates}}
}

func defaultPolicy() union.PolicyView {
	return policyView(sha(10), sha(11), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true), unionGate("lint", sha(14), false))
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigWith(t, rigOpts{})
}

func newRigWith(t *testing.T, o rigOpts) *rig {
	t.Helper()
	r := &rig{
		t: t, clock: storetest.NewClock(), logs: &bytes.Buffer{}, feats: map[string]*feature{}, flags: baseFlags(),
		merges: &fakeMerges{by: map[mergeKey]verify.MergedChange{}}, expandPRs: map[string]int{},
	}
	var err error
	if o.store != nil {
		r.st = o.store(t, r.clock.Now)
	} else {
		if r.st, err = memstore.New(r.clock.Now); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.st.Close() })
	}
	r.fg = &countingForge{Forge: fake.New(r.now)}
	ctx := t.Context()
	if r.repo, err = r.fg.AddRepo(ctx, "app", false); err != nil {
		t.Fatal(err)
	}
	r.accepted = &fakeAccepted{repo: r.repo, by: map[acceptedKey]acceptance.Qualification{}}
	r.plans = &fakePlans{repo: r.repo, keys: map[string]string{}, numbers: map[string]int{}, repos: map[string]forge.RepoID{}}
	r.cands = &fakeCands{cand: union.Candidate{SHA: sha(3), ArtifactDigest: digest(1)}}
	r.anc = &fakeAncestry{deny: map[[2]string]bool{}}
	r.pol = &fakePolicies{view: defaultPolicy()}
	r.cad = &fakeCadence{d: 2 * time.Hour}
	r.trees = &fakeTrees{trees: map[string]fs.FS{}}
	r.trees.set(sha(3), mkTree(t, r.flags))
	r.ver = &fakeVerifier{}
	r.disp = &fakeDispatcher{}
	r.results = &fakeResults{}
	r.halt = &fakeHalt{}
	r.costs = &fakeCosts{}
	r.pager = &fakePager{}
	r.changes = &fakeChanges{}
	r.inv = &fakeInverses{script: map[int]union.InverseStatus{}}
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.cfg = union.Config{
		Forge: forgeName, FactoryActorID: r.fg.FactoryActor().ID, BuildVersion: "test-build", Clock: r.now, Logger: log,
		PollEvery: time.Minute, JobTimeout: 6 * time.Hour, MaxAttempts: 3, InverseRetries: 3,
	}
	if o.cfg != nil {
		o.cfg(&r.cfg)
	}
	deps := union.Deps{
		Store: r.st, Repos: staticRepos{string(r.repo)}, Accepted: r.accepted, Plans: r.plans, Candidates: r.cands, Ancestry: r.anc,
		Policies: r.pol, Cadence: r.cad, Trees: r.trees, Verifier: r.ver, Dispatcher: r.disp, Results: r.results, Halt: r.halt,
		Forge: r.fg, Merges: r.merges, Costs: r.costs, Pager: r.pager, Changes: r.changes, Inverses: r.inv, Rand: newCounterRand(),
	}
	if o.noCosts {
		deps.Costs = nil
	}
	if o.mut != nil {
		o.mut(&deps)
	}
	if r.svc, err = union.New(deps, r.cfg); err != nil {
		t.Fatal(err)
	}
	r.setActive(sha(10))
	return r
}

// deps are the rig's collaborators.
func (r *rig) deps() union.Deps {
	return union.Deps{
		Store: r.st, Repos: staticRepos{string(r.repo)}, Accepted: r.accepted, Plans: r.plans, Candidates: r.cands, Ancestry: r.anc,
		Policies: r.pol, Cadence: r.cad, Trees: r.trees, Verifier: r.ver, Dispatcher: r.disp, Results: r.results, Halt: r.halt,
		Forge: r.fg, Merges: r.merges, Costs: r.costs, Pager: r.pager, Changes: r.changes, Inverses: r.inv, Rand: newCounterRand(),
	}
}

// serviceWith is another service over the rig's store and collaborators, configured by mut over the rig's config.
func (r *rig) serviceWith(mut func(*union.Config)) *union.Service {
	r.t.Helper()
	cfg := r.cfg
	mut(&cfg)
	svc, err := union.New(r.deps(), cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return svc
}

// setActive puts the repository's active policy row at the revision.
func (r *rig) setActive(rev string) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		cur, gerr := tx.Get(ctx, store.KindRepo, string(r.repo))
		var ver store.Version
		var expectRev string
		if gerr == nil {
			ver, expectRev = cur.Version, cur.CurrentRevision
		} else if !errors.Is(gerr, store.ErrNotFound) {
			return gerr
		}
		_, perr := tx.Put(ctx, store.Row{
			Kind: store.KindRepo, ID: string(r.repo), Repo: string(r.repo), CurrentRevision: rev, SchemaVersion: 1, Payload: json.RawMessage(`{}`),
		}, ver, expectRev)
		return perr
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// newFeature opens a feature issue whose plan says the switch is key. Its Acceptance has not passed.
func (r *rig) newFeature(name, key string) *feature {
	r.t.Helper()
	author, err := r.fg.AddActor(r.t.Context(), "u-"+name, forge.ActorUser)
	if err != nil {
		r.t.Fatal(err)
	}
	issue, err := r.fg.AddIssue(r.t.Context(), r.repo, author, "Feature "+name, "body")
	if err != nil {
		r.t.Fatal(err)
	}
	f := &feature{issue: issue, key: key, sha: sha(1 + len(r.feats))}
	r.feats[name] = f
	r.plans.mu.Lock()
	r.plans.keys[issue.NodeID] = key
	r.plans.numbers[issue.NodeID] = issue.Number
	r.plans.mu.Unlock()
	return f
}

// pass makes the feature pass Acceptance under the run, and tells the observer as the pass transaction does.
func (r *rig) pass(f *feature, run string) {
	r.t.Helper()
	f.run = run
	r.accepted.set(f.issue.Number, acceptance.Qualification{Passed: true, Reason: acceptance.QualQualified, RunID: run, CandidateSHA: f.sha, PlanRevision: "plan-1", IntentRevision: "intent-1"})
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		return r.svc.FeaturePassed(ctx, tx, acceptance.PassObservation{
			Repo: r.repo, Node: f.issue.NodeID, Number: f.issue.Number, RunID: run, CandidateSHA: f.sha, PlanRevision: "plan-1", IntentRevision: "intent-1",
		})
	})
	if err != nil {
		r.t.Fatalf("FeaturePassed: %v", err)
	}
}

// unpass makes the feature's qualification fail with the reason, as a repair or a new plan would.
func (r *rig) unpass(f *feature, reason string) {
	r.accepted.set(f.issue.Number, acceptance.Qualification{Reason: reason})
}

func (r *rig) fn() (func(context.Context, store.Txn) error, error) {
	return r.svc.RereadTrain(r.t.Context(), r.repo)
}

// reread is one re-read and its transaction, as the loop runs it.
func (r *rig) reread() error {
	r.t.Helper()
	fn, err := r.fn()
	if err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	return r.st.Tx(r.t.Context(), fn)
}

func (r *rig) mustReread() {
	r.t.Helper()
	if err := r.reread(); err != nil {
		r.t.Fatalf("reread: %v", err)
	}
}

// tick advances the clock a poll interval and re-reads.
func (r *rig) tick() {
	r.t.Helper()
	r.clock.Advance(time.Minute)
	r.mustReread()
}

// ---- reading rows ----

func repoHex(repo forge.RepoID) string {
	sum := sha256.Sum256([]byte(repo))
	return hex.EncodeToString(sum[:])
}

func (r *rig) rowRaw(id string) (store.Row, bool) {
	r.t.Helper()
	var row store.Row
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindTrain, id)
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

type schedView struct {
	Seq       int    `json:"seq"`
	Current   string `json:"current"`
	LastSlotS string `json:"last_slot"`
	LastRun   *struct {
		Train string `json:"train"`
	} `json:"last_run"`
	LastAbort *struct {
		Fingerprint string `json:"fingerprint"`
		Train       string `json:"train"`
	} `json:"last_abort"`
	After    string   `json:"after"`
	Recovery string   `json:"recovery"`
	Epoch    string   `json:"epoch"`
	Owed     []string `json:"owed"`
	Stop     *struct {
		Train         string    `json:"train"`
		Recovery      string    `json:"recovery"`
		Reason        string    `json:"reason"`
		Since         time.Time `json:"since"`
		LastEligible  string    `json:"last_eligible"`
		Paged         bool      `json:"paged"`
		FailingChecks []string  `json:"failing_checks"`
		Candidate     struct {
			SHA      string `json:"sha"`
			Artifact string `json:"artifact"`
		} `json:"candidate"`
	} `json:"stop"`
	LastEligible *struct {
		Train string `json:"train"`
		Seq   int    `json:"seq"`
		Exact string `json:"exact"`
	} `json:"last_eligible"`
	Pending []struct {
		Node     string `json:"node"`
		Number   int    `json:"number"`
		RunID    string `json:"run_id"`
		Train    string `json:"train"`
		Finished int    `json:"finished"`
	} `json:"pending"`
	Proposals []struct {
		Ref string `json:"ref"`
	} `json:"proposals"`
	ExpandPending []struct {
		Change      string `json:"change"`
		ExpandMerge string `json:"expand_merge"`
		Train       string `json:"train"`
		Manifest    string `json:"manifest"`
	} `json:"expand_pending"`
	Finished []struct {
		ID       string   `json:"id"`
		Verdict  string   `json:"verdict"`
		Exact    string   `json:"exact"`
		Features []string `json:"features"`
	} `json:"finished"`
	ContractAssignments []struct {
		Change      string `json:"change"`
		ExpandTrain string `json:"expand_train"`
		Train       string `json:"train"`
	} `json:"contract_assignments"`
}

func (r *rig) sched() schedView {
	r.t.Helper()
	row, ok := r.rowRaw("sched:" + repoHex(r.repo))
	if !ok {
		return schedView{}
	}
	var v schedView
	if err := json.Unmarshal(row.Payload, &v); err != nil {
		r.t.Fatal(err)
	}
	return v
}

type trainView struct {
	ID          string `json:"id"`
	Seq         int    `json:"seq"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	Fingerprint string `json:"fingerprint"`
	Features    []struct {
		Node      string `json:"node"`
		SwitchKey string `json:"switch_key"`
	} `json:"features"`
	LeftOut []struct {
		Number int    `json:"number"`
		Reason string `json:"reason"`
	} `json:"left_out"`
	Candidate struct {
		SHA      string `json:"sha"`
		Artifact string `json:"artifact"`
	} `json:"candidate"`
	Legs          map[string]string   `json:"legs"`
	Unsatisfiable map[string][]string `json:"unsatisfiable"`
	Manifests     []struct {
		ID             string `json:"id"`
		EnvelopeDigest string `json:"envelope_digest"`
	} `json:"manifests"`
	Rejections []struct {
		Leg    string `json:"leg"`
		Code   string `json:"code"`
		Key    string `json:"key"`
		Detail string `json:"detail"`
	} `json:"rejections"`
	ProposalRef string `json:"proposal_ref"`
	Jobs        []struct {
		Manifest string `json:"manifest"`
		Attempt  int    `json:"attempt"`
		Note     string `json:"note"`
		Gate     struct {
			CheckID string `json:"checkId"`
		} `json:"gate"`
		Recorded *struct {
			Conclusion string `json:"conclusion"`
			Evidence   string `json:"evidence"`
		} `json:"recorded"`
	} `json:"jobs"`
	Failing []struct {
		Legs     []string `json:"legs"`
		Manifest string   `json:"manifest"`
	} `json:"failing"`
	Reasons         []string `json:"reasons"`
	CostRecorded    bool     `json:"cost_recorded"`
	Kind            string   `json:"kind"`
	Recovery        string   `json:"recovery"`
	Ejects          []string `json:"ejects"`
	RecoveryStarted bool     `json:"recovery_started"`
	Epoch           string   `json:"epoch"`
}

// marker is the marker line of a receipt of the train: the epoch, when the train has one, follows the train ID.
func (v trainView) marker(event string) string {
	id := v.ID
	if v.Epoch != "" {
		id += "@" + v.Epoch
	}
	return "<!-- lightsout:union:" + id + ":" + event + " -->"
}

func (r *rig) train(seq int) trainView {
	r.t.Helper()
	row, ok := r.rowRaw("train:" + repoHex(r.repo) + ":" + strconv.Itoa(seq))
	if !ok {
		r.t.Fatalf("train %d has no row", seq)
	}
	var v trainView
	if err := json.Unmarshal(row.Payload, &v); err != nil {
		r.t.Fatal(err)
	}
	return v
}

func (r *rig) hasTrain(seq int) bool {
	_, ok := r.rowRaw("train:" + repoHex(r.repo) + ":" + strconv.Itoa(seq))
	return ok
}

func (r *rig) wantState(seq int, state string) trainView {
	r.t.Helper()
	v := r.train(seq)
	if v.State != state {
		r.t.Fatalf("train %d state = %q (%s), want %q", seq, v.State, v.Reason, state)
	}
	return v
}

func (r *rig) trainRows() int {
	n := 0
	for seq := 1; seq < 100; seq++ {
		if !r.hasTrain(seq) {
			break
		}
		n++
	}
	return n
}

func (r *rig) comments(f *feature) []forge.Comment {
	r.t.Helper()
	cs, err := r.fg.ListComments(r.t.Context(), r.repo, f.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	return cs
}

func (r *rig) labels(f *feature) []string {
	r.t.Helper()
	is, err := r.fg.GetIssue(r.t.Context(), r.repo, f.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, l := range is.Labels {
		if strings.HasPrefix(l, "lightsout:union-") {
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return out
}

func (r *rig) audits(target string) []audit.Entry {
	r.t.Helper()
	entries, err := r.st.Decisions().Read(r.t.Context(), 1, 10000)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []audit.Entry
	for i := range entries {
		if e := &entries[i]; e.Subject.Kind == audit.SubjectTrain && e.Target == target {
			out = append(out, *e)
		}
	}
	return out
}

// ---- driving CI ----

// ciResult makes every job finish with conclusion(job).
func (r *rig) ci(conclusion func(union.Job) candidate.Conclusion) {
	r.results.set(func(j union.Job) (union.Execution, bool) {
		c := conclusion(j)
		jobConclusion := forge.ConclusionSuccess
		if c == candidate.ConclusionFailure {
			// A failure has a live failing job behind it, as a success has a successful one (SEC-11).
			jobConclusion = forge.ConclusionFailure
		}
		return union.Execution{
			Gate: j.Gate, Source: j.Source, Artifact: j.Artifact, Configuration: j.Configuration,
			Conclusion: c, Evidence: "ci-run-" + strconv.Itoa(j.Attempt),
			Jobs: []forge.JobExecution{{Repo: r.repo, CandidateSHA: j.Source, Conclusion: jobConclusion, RunID: "run-" + j.Key[len(j.Key)-6:], JobID: "job-1", RunAttempt: "1"}},
		}, true
	})
}

func allSuccess(union.Job) candidate.Conclusion { return candidate.ConclusionSuccess }

// flagVariant is the variant of the flag in the job's switch values.
func flagVariant(j union.Job, key string) string {
	for _, f := range j.Flags {
		if f.Key == key {
			return f.Variant
		}
	}
	return ""
}

// startTrain runs the re-read that writes the train, and the one after it that sends its first attempts: a running
// train with its jobs dispatched.
func (r *rig) startTrain() trainView {
	r.t.Helper()
	r.mustReread()
	if s := r.sched(); s.Current != "" {
		r.mustReread()
	}
	v := r.train(r.sched().Seq)
	if v.State != "running" {
		r.t.Fatalf("train %d is %q (%s), want running", v.Seq, v.State, v.Reason)
	}
	return v
}

// finishTrain polls until the train is not running.
func (r *rig) finishTrain() trainView {
	r.t.Helper()
	for range 12 {
		r.tick()
		if s := r.sched(); s.Current == "" {
			return r.train(s.Seq)
		}
	}
	r.t.Fatal("the train did not finish")
	return trainView{}
}

// manifestOf builds the manifest of a proposal over the rig's tree, policy and a candidate, as a train would.
func (r *rig) manifestOf(source, artifact string, values map[string]string) candidate.Manifest {
	r.t.Helper()
	m, err := candidate.Build(r.t.Context(), r.trees, r.ver, candidate.Input{
		Forge: forgeName, Repo: r.repo, Source: source, ArtifactDigest: artifact, Policy: r.pol.view.Effective, Proposal: values,
	})
	if err != nil {
		r.t.Fatalf("Build: %v", err)
	}
	return m
}

// manifest reads and decodes a stored manifest row.
func (r *rig) manifest(id string) candidate.Manifest {
	r.t.Helper()
	row, ok := r.rowRaw("manifest:" + repoHex(r.repo) + ":" + strings.TrimPrefix(id, "sha256:"))
	if !ok {
		r.t.Fatalf("manifest %s has no row", id)
	}
	var env candidate.Envelope
	if err := json.Unmarshal(row.Payload, &env); err != nil {
		r.t.Fatal(err)
	}
	m, err := candidate.Decode(env)
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}
