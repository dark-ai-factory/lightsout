// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/backendtest"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/store/storetest"
	"github.com/elliott-davis/lightsout/internal/suitecap"
)

const (
	hoRepo      = forge.RepoID("github:1")
	hoIntent    = "intent-1"
	privMarker  = "PRIVATE-MARKER-7f3a"
	reasonMark  = "REASON-MARKER-9c1d"
	holdoutApp  = "lightsout-holdout"
	opIssueGrnt = "holdout.issue-grant"
)

func hoSuite(issue int) holdout.SuiteID { return holdout.SuiteID{Repo: hoRepo, Issue: issue} }

// hoVerifier maps test credentials to workloads: "qe:<issue>", "reviewer:<issue>", "scheduler",
// "runner:<assignment>" and, for roles with no access, "coder:<issue>", "pr-reviewer:<issue>", "customer-ci:<issue>". The QE and reviewer assignments are the suite's, as WI-30 will issue them.
type hoVerifier struct{}

func (hoVerifier) Verify(_ context.Context, c holdout.Credential) (holdout.Workload, error) {
	kind, arg, _ := strings.Cut(string(c), ":")
	issue, _ := strconv.Atoi(arg)
	switch kind {
	case "qe":
		return holdout.Workload{Role: holdout.RoleQE, Repo: hoRepo, Assignment: hoSuite(issue).Assignment(), Principal: "qe-agent", Session: "s-qe"}, nil
	case "reviewer":
		return holdout.Workload{Role: holdout.RoleScenarioReviewer, Repo: hoRepo, Assignment: hoSuite(issue).Assignment(), Principal: "rev-agent", Session: "s-rev"}, nil
	case "qe-huge": // a QE whose assignment names the out-of-range suite
		return holdout.Workload{Role: holdout.RoleQE, Repo: hoRepo, Assignment: holdout.SuiteID{Repo: hoRepo, Issue: math.MaxInt32 + 1}.Assignment(), Principal: "qe-agent", Session: "s-qe"}, nil
	case "scheduler":
		return holdout.Workload{Role: holdout.RoleAcceptanceScheduler, Repo: hoRepo, Principal: "acceptance-scheduler", Session: "s-sch"}, nil
	case "coder", "pr-reviewer", "customer-ci":
		// Roles the store does not know: they hold repo-scoped credentials but no holdout role.
		return holdout.Workload{Role: holdout.Role(kind), Repo: hoRepo, Assignment: hoSuite(issue).Assignment(), Principal: kind + "-agent", Session: "s-" + kind}, nil
	case "runner":
		return holdout.Workload{Role: holdout.RoleAcceptanceRunner, Repo: hoRepo, Principal: "runner", Session: "s-" + arg, Assignment: arg}, nil
	}
	return holdout.Workload{}, errors.New("unverified")
}

// hoIntents is an intent source with an optional hook that runs inside every lookup.
type hoIntents struct {
	mu   sync.Mutex
	hook func(ctx context.Context, suite holdout.SuiteID)
}

func (i *hoIntents) Current(ctx context.Context, suite holdout.SuiteID) (holdout.IntentState, error) {
	i.mu.Lock()
	hook := i.hook
	i.mu.Unlock()
	if hook != nil {
		hook(ctx, suite)
	}
	return holdout.IntentState{Approved: hoIntent, ScenarioIDs: []string{"SC-1", "SC-2"}}, nil
}

func (i *hoIntents) setHook(h func(ctx context.Context, suite holdout.SuiteID)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.hook = h
}

// hoEnv is a holdout store over a real database.
type hoEnv struct {
	t       *testing.T
	owner   string
	runURL  string
	clock   *storetest.Clock
	intents *hoIntents
	mod     func(*pgstore.Config)
	limits  holdout.RevisionLimits // when set, the revision limits of the stores built; else the base limit
	st      *pgstore.Store
	hs      *holdout.Store
}

// newHoEnv migrates a fresh schema and opens it as the runtime role, which is how production runs.
func newHoEnv(t *testing.T, mod func(*pgstore.Config)) *hoEnv {
	t.Helper()
	e := &hoEnv{t: t, owner: newSchema(t), clock: storetest.NewClock(), intents: &hoIntents{}, mod: mod}
	role := newRole(t, -1)
	e.st = openAsRole(t, e.owner, role, e.clock.Now, mod)
	e.runURL = roleURL(t, e.owner, role)
	e.putHalt(false) // running, so RecordOutcome's halt fence passes
	e.hs = e.build(e.st)
	return e
}

func (e *hoEnv) build(st *pgstore.Store) *holdout.Store {
	e.t.Helper()
	return e.buildWith(st, st.Holdouts(), rowHalt{t: e.t, id: hoInstall})
}

func (e *hoEnv) buildWith(st *pgstore.Store, backend holdout.Backend, halt holdout.HaltState) *holdout.Store {
	e.t.Helper()
	log, err := audit.New(st.Denials(), e.clock.Now)
	if err != nil {
		e.t.Fatal(err)
	}
	limits := e.limits
	if limits == nil {
		limits = holdouttest.FixedLimits(holdout.BaseRevisionLimit)
	}
	hs, err := holdout.New(holdout.Config{
		LayerCaps: holdout.LayerCaps{"go": holdout.MaxScenarios, "go-integration": holdout.MaxScenarios, "cypress": holdout.MaxScenarios},
		Limits:    limits,
		Halt:      halt, Backend: backend, Verifier: hoVerifier{}, Intents: e.intents, Issues: &holdouttest.Issues{}, Audit: log, Clock: e.clock.Now,
		GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return hs
}

// openAnother opens a second store on the same database, as another process would.
func (e *hoEnv) openAnother() (*pgstore.Store, *holdout.Store) {
	e.t.Helper()
	st := openOnly(e.t, e.runURL, e.clock.Now, func(c *pgstore.Config) {
		c.AllowOwnerRuntime, c.Logger = false, nil
		if e.mod != nil {
			e.mod(c)
		}
	})
	return st, e.build(st)
}

// restart closes the store and opens a new one on the same database.
func (e *hoEnv) restart() {
	e.t.Helper()
	if err := e.st.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.st, e.hs = e.openAnother()
}

func hoBundle(issue int, parent holdout.Revision, content string) holdout.Bundle {
	return holdout.Bundle{
		Suite: hoSuite(issue), Parent: parent, IntentRevision: hoIntent,
		Scenarios: []holdout.Binding{
			{ScenarioID: "SC-2", Layer: "cypress", Entry: "case-b", Private: []string{"case-b2"}},
			{ScenarioID: "SC-1", Layer: "go-integration", Entry: "case-a", Private: []string{"case-a2"}},
		},
		Files: []holdout.File{
			{Path: "tests/a_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package a // " + content)},
			{Path: "fixtures/blob.bin", Mode: 0o644, Kind: holdout.KindFixture, Bytes: []byte{0x00, 0xff, 0x00, 0xfe}},
		},
	}
}

func (e *hoEnv) propose(issue int, b holdout.Bundle) (holdout.Revision, error) {
	return e.hs.Propose(e.t.Context(), holdout.Credential("qe:"+strconv.Itoa(issue)), b)
}

func (e *hoEnv) approve(issue int, rev holdout.Revision) error {
	_, err := e.hs.Review(e.t.Context(), holdout.Credential("reviewer:"+strconv.Itoa(issue)), holdout.ReviewRequest{
		Suite: hoSuite(issue), Revision: rev, IntentRevision: hoIntent, Verdict: holdout.VerdictApprove,
	})
	return err
}

// active proposes and approves a first revision of the suite.
func (e *hoEnv) active(issue int, content string) holdout.Revision {
	e.t.Helper()
	rev, err := e.propose(issue, hoBundle(issue, "", content))
	if err != nil {
		e.t.Fatalf("propose: %v", err)
	}
	if err = e.approve(issue, rev); err != nil {
		e.t.Fatalf("review: %v", err)
	}
	return rev
}

func hoRun(rev holdout.Revision) holdout.RunRecord {
	return holdout.RunRecord{
		RunID: "run-1", Suite: hoSuite(7), SuiteRevision: rev, IntentRevision: hoIntent,
		CandidateSHA: strings.Repeat("a", 40), ArtifactDigest: "sha256:" + strings.Repeat("b", 64),
		SwitchConfigDigest: "sha256:" + strings.Repeat("c", 64), SwitchKey: hoSwitchKey, SwitchConfig: hoSwitchConfig,
		Assignment: "asg-1",
	}
}

// hoSwitchKey and hoSwitchConfig are a feature key and a canonical SwitchConfig v2 text. holdout must not import
// acceptance, so the text is a literal.
const (
	hoSwitchKey    = "feature-a"
	hoSwitchConfig = `{"v":2,"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","flag_set":"sha256:` +
		`cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","feature":"feature-a","overrides":[{"key":"feature-a","variant":"on"}]}`
)

// grant issues run-1 on assignment asg-1 for suite 7, the one every test here uses.
func (e *hoEnv) grant(rev holdout.Revision) (holdout.Grant, error) {
	return e.hs.IssueGrant(e.t.Context(), "scheduler", hoRun(rev))
}

// open opens the first attempt of a run as the runner of assignment asg-1.
func (e *hoEnv) open(runID string) (*holdout.Reader, error) {
	return e.hs.Open(e.t.Context(), "runner:asg-1", runID, 1)
}

// chain reads and verifies one audit chain.
func chain(t *testing.T, b audit.Backend, clock func() time.Time) []audit.Entry {
	t.Helper()
	l, err := audit.New(b, clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Verify(t.Context()); err != nil {
		t.Fatalf("verify chain: %v", err)
	}
	var out []audit.Entry
	for from := uint64(1); ; {
		page, rerr := l.Read(t.Context(), from, audit.MaxReadLimit)
		if rerr != nil {
			t.Fatal(rerr)
		}
		out = append(out, page...)
		if len(page) < audit.MaxReadLimit {
			return out
		}
		from = page[len(page)-1].Seq + 1
	}
}

func countEntries(entries []audit.Entry, target, outcome string) int {
	n := 0
	for i := range entries {
		if entries[i].Target == target && entries[i].Outcome == outcome {
			n++
		}
	}
	return n
}

func entriesText(entries []audit.Entry) string {
	var sb strings.Builder
	for i := range entries {
		fmt.Fprintf(&sb, "%+v\n", entries[i])
	}
	return sb.String()
}

// conformance runs the backend conformance suite over a fresh database per case.
func conformance(t *testing.T, runtime bool) {
	t.Helper()
	baseURL(t)
	type handle struct {
		st  *pgstore.Store
		url string
		mod func(*pgstore.Config)
	}
	var mu sync.Mutex
	handles := map[holdout.Backend]handle{}
	remember := func(st *pgstore.Store, h handle) holdout.Backend {
		b := st.Holdouts()
		mu.Lock()
		defer mu.Unlock()
		h.st = st
		handles[b] = h
		return b
	}
	// Small pools: the cases run in parallel against one server and every store pins its connections.
	small := func(c *pgstore.Config) { c.MaxConns, c.ReservedConns, c.HoldoutConns = 1, 1, 2 }
	live := make(chan struct{}, 2) // at most this many stores are open at once
	clock := storetest.NewClock()
	backendtest.Run(t,
		func(t *testing.T) holdout.Backend {
			t.Helper()
			live <- struct{}{}
			t.Cleanup(func() { <-live })
			u := newSchema(t)
			if runtime {
				role := newRole(t, -1)
				st := openAsRole(t, u, role, clock.Now, small)
				return remember(st, handle{url: roleURL(t, u, role), mod: func(c *pgstore.Config) { small(c); c.AllowOwnerRuntime, c.Logger = false, nil }})
			}
			st := open(t, u, clock.Now, small)
			return remember(st, handle{url: u, mod: small})
		},
		func(t *testing.T, b holdout.Backend) holdout.Backend {
			t.Helper()
			mu.Lock()
			h, ok := handles[b]
			mu.Unlock()
			if !ok {
				t.Fatal("unknown backend")
			}
			if err := h.st.Close(); err != nil {
				t.Fatal(err)
			}
			return remember(openOnly(t, h.url, clock.Now, h.mod), h)
		})
}

func TestHoldoutConformance_PG(t *testing.T) { // INT-6, INT-9, NFR-4
	conformance(t, false)
}

func TestHoldoutConformance_RuntimeRole_PG(t *testing.T) { // INT-6, INT-9, NFR-4
	conformance(t, true)
}

// assertRerunSurvivesRestart issues and opens run-2 on the correction, restarts, and checks that both runs kept their
// state (INT-9).
func assertRerunSurvivesRestart(t *testing.T, e *hoEnv, second holdout.Revision) {
	t.Helper()
	ctx := t.Context()
	// INT-9 rerun Acceptance on the correction.
	rr := hoRun(second)
	rr.RunID, rr.Assignment = "run-2", "asg-2"
	if _, err := e.hs.IssueGrant(ctx, "scheduler", rr); err != nil {
		t.Fatalf("IssueGrant for the rerun on the correction: %v", err)
	}
	if rd2, oerr := e.hs.Open(ctx, "runner:asg-2", "run-2", 1); oerr != nil || rd2 == nil {
		t.Fatalf("Open of the rerun: %v", oerr)
	}
	e.restart()
	err := e.st.Holdouts().View(ctx, hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		r1, r2 := st.Runs["run-1"], st.Runs["run-2"]
		if r1 == nil || r2 == nil || len(r1.Attempts) != 1 || len(r2.Attempts) != 1 {
			return fmt.Errorf("runs after restart: %+v", st.Runs)
		}
		if o := r1.Attempts[0].Outcome; o == nil || !slices.Equal(o.FailedScenarios, []string{"SC-1"}) ||
			o.Symptoms["SC-1"] != holdout.SymptomTimeout {
			return fmt.Errorf("run-1 outcome lost: %+v", o)
		}
		if !r2.Attempts[0].Opened {
			return errors.New("run-2 attempt 1 is not opened")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHoldoutSurvivesRestart_PG(t *testing.T) { // INT-6, INT-9, NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	ctx := t.Context()
	first := e.active(7, privMarker)
	if _, err := e.grant(first); err != nil {
		t.Fatal(err)
	}
	rd, err := e.open("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := rd.File("tests/a_test.go"); !ok || !strings.Contains(string(f.Bytes), privMarker) {
		t.Fatal("the reader lost the private file")
	}
	if err = e.hs.RecordOutcome(ctx, "runner:asg-1", "run-1", 1, holdout.Outcome{
		FailedScenarios: []string{"SC-1"}, Symptoms: map[string]holdout.Symptom{"SC-1": holdout.SymptomTimeout},
	}); err != nil {
		t.Fatal(err)
	}

	e.restart()

	if _, err = e.open("run-1"); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("the grant is redeemed once, across a restart: %v", err)
	}
	st, err := e.hs.Status(ctx, "qe:7", hoSuite(7))
	if err != nil || st.Head != first || st.Status != holdout.StatusFrozen {
		t.Fatalf("status after restart: %+v, %v", st, err)
	}
	view, err := e.hs.Read(ctx, "qe:7", hoSuite(7), first)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, f := range view.Bundle.Files {
		found = found || strings.Contains(string(f.Bytes), privMarker)
	}
	if !found {
		t.Fatal("Read after restart lost the private bytes")
	}
	if _, err = e.propose(7, hoBundle(7, first, "plain successor")); !errors.Is(err, holdout.ErrFrozen) {
		t.Fatalf("a plain successor of a frozen revision: %v, want ErrFrozen", err)
	}
	corr := hoBundle(7, first, "the correction")
	corr.Correction = &holdout.Correction{Replaces: first, FailedRun: "run-1", Reason: "fix the assertion"}
	second, err := e.propose(7, corr)
	if err != nil {
		t.Fatalf("a correction citing the failed run: %v", err)
	}
	if err = e.approve(7, second); err != nil {
		t.Fatal(err)
	}
	if st, err = e.hs.Status(ctx, "qe:7", hoSuite(7)); err != nil || st.Head != second || st.Status != holdout.StatusActive {
		t.Fatalf("status after the correction: %+v, %v", st, err)
	}
	// INT-9 rerun Acceptance on the correction.
	assertRerunSurvivesRestart(t, e, second)
	third, err := e.propose(7, hoBundle(7, second, "a third"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.hs.Review(ctx, "reviewer:7", holdout.ReviewRequest{
		Suite: hoSuite(7), Revision: third, IntentRevision: hoIntent, Verdict: holdout.VerdictReject,
		Mismatched: []string{"SC-1"}, Reason: reasonMark,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertRejectionSurvivesRestart(t, e, second)

	denials := chain(t, e.st.Denials(), e.clock.Now)
	decisions := chain(t, e.st.Decisions(), e.clock.Now)
	if countEntries(decisions, "holdout.propose", "ok") != 4 || countEntries(decisions, "holdout.open", "ok") != 2 {
		t.Errorf("write entries are not on the decision chain: %s", entriesText(decisions))
	}
	if countEntries(denials, "holdout.open", "denied") == 0 {
		t.Error("the reused-grant denial is not on the denial chain")
	}
	for _, m := range []string{privMarker, reasonMark} {
		if strings.Contains(entriesText(denials), m) || strings.Contains(entriesText(decisions), m) {
			t.Errorf("%s reached the audit log", m)
		}
	}
}

// assertRejectionSurvivesRestart rejects the first revision of suite 8 and restarts the store. That leaves suite 8
// with no usable head, so the rejection's blocking scenarios must survive the restart and hold the hand-off back
// (INT-9). Suite 7's own rejection no longer blocks: its head is the eligible revision wantHead.
func assertRejectionSurvivesRestart(t *testing.T, e *hoEnv, wantHead holdout.Revision) {
	t.Helper()
	ctx := t.Context()
	firstOf8, err := e.propose(8, hoBundle(8, "", "rejected first"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.hs.Review(ctx, "reviewer:8", holdout.ReviewRequest{
		Suite: hoSuite(8), Revision: firstOf8, IntentRevision: hoIntent, Verdict: holdout.VerdictReject,
		Mismatched: []string{"SC-1"}, Reason: reasonMark,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.restart()
	blocked, err := e.hs.Status(ctx, "qe:8", hoSuite(8))
	if err != nil {
		t.Fatal(err)
	}
	if blocked.Eligible || !slices.Equal(blocked.Blocking, []string{"SC-1"}) {
		t.Errorf("status after the rejection and a restart: eligible=%v blocking=%v, want not eligible and [SC-1]", blocked.Eligible, blocked.Blocking)
	}
	if st, serr := e.hs.Status(ctx, "qe:7", hoSuite(7)); serr != nil || !st.Eligible || st.Head != wantHead || len(st.Blocking) != 0 {
		t.Errorf("suite 7 after the restart: %+v, %v; want its eligible head %s and nothing blocking", st, serr, wantHead)
	}
}

func TestHoldoutGrantRedeemedOnceAcrossProcesses_PG(t *testing.T) { // INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "once")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	_, second := e.openAnother()
	stores := []*holdout.Store{e.hs, second}
	const callers = 6
	b := newBarrier(callers)
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.wait()
			_, err := stores[i%2].Open(t.Context(), "runner:asg-1", "run-1", 1)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	won := 0
	for err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, holdout.ErrDenied):
			t.Errorf("a loser got %v, want ErrDenied", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d openers won, want exactly 1", won)
	}
	if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.open", "ok"); n != 1 {
		t.Errorf("%d open entries, want 1", n)
	}
}

func hoRecord(target string) audit.Record { return storetest.Record(target) }

func TestHoldoutCommitConflictRollsBackAudit_PG(t *testing.T) { // NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	b := e.st.Holdouts()
	ctx := t.Context()
	withRun := func(st *holdout.State, suite holdout.SuiteID, id, assignment string) {
		st.Runs = map[string]*holdout.RunState{id: {
			Record:   holdout.RunRecord{RunID: id, Suite: suite},
			Attempts: []holdout.AttemptState{{Number: 1, Assignment: assignment}},
		}}
	}
	if err := b.Update(ctx, hoSuite(1), func(st *holdout.State, _ holdout.WriteTx) error {
		withRun(st, hoSuite(1), "r", "asg-a")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	err := b.Update(ctx, hoSuite(2), func(st *holdout.State, tx holdout.WriteTx) error {
		a, ok := tx.(holdout.Auditor)
		if !ok {
			t.Fatal("the transaction is not an Auditor")
		}
		if _, aerr := a.Append(ctx, hoRecord("holdout.b-entry")); aerr != nil {
			return aerr
		}
		withRun(st, hoSuite(2), "r", "asg-b")
		return nil
	})
	if !errors.Is(err, holdout.ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
	if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.b-entry", "ok"); n != 0 {
		t.Errorf("the refused commit left %d decision entries", n)
	}
}

func TestIssueGrantKilledSessionWritesNoOK_PG(t *testing.T) { // NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "kill")
	adm := admin(t, e.owner)
	var killed int64
	e.intents.setHook(func(ctx context.Context, _ holdout.SuiteID) {
		tag, err := adm.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
WHERE application_name = $1 AND datname = current_database() AND state = 'idle in transaction'`, holdoutApp)
		if err != nil {
			t.Errorf("terminate: %v", err)
		}
		killed += tag.RowsAffected()
	})
	_, err := e.grant(rev)
	if err == nil {
		t.Fatal("IssueGrant on a killed session succeeded")
	}
	e.intents.setHook(nil)
	if killed == 0 {
		t.Fatal("the hook killed nothing")
	}
	for name, b := range map[string]audit.Backend{"decision": e.st.Decisions(), "denial": e.st.Denials()} {
		if n := countEntries(chain(t, b, e.clock.Now), opIssueGrnt, "ok"); n != 0 {
			t.Errorf("%s chain has %d issue-grant ok entries after a failed call", name, n)
		}
	}
	// The pool recovers: the same call works now.
	if _, err = e.grant(rev); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestHoldoutPerSuiteLockIsolation_PG(t *testing.T) { // INT-6
	baseURL(t)
	// Three holdout connections: A's blocked update holds one, suite B's writer needs a second and A's second
	// writer a third.
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout, c.HoldoutConns = 500*time.Millisecond, 3 })
	revA := e.active(7, "a")
	e.active(9, "c")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.intents.setHook(func(_ context.Context, s holdout.SuiteID) {
		if s == hoSuite(7) {
			once.Do(func() { close(started) })
			<-release
		}
	})
	done := make(chan error, 1)
	go func() {
		_, err := e.grant(revA)
		done <- err
	}()
	<-started

	// Other suites are not blocked by A's lock, even though A holds it for longer than lock_timeout.
	if _, err := e.propose(8, hoBundle(8, "", "b")); err != nil {
		t.Errorf("propose on suite B while A is locked: %v", err)
	}
	if _, ok, err := e.st.Holdouts().SuiteOfRun(t.Context(), "nope"); ok || err != nil {
		t.Errorf("SuiteOfRun while A is locked: %v %v", ok, err)
	}
	if _, err := e.hs.Status(t.Context(), "qe:9", hoSuite(9)); err != nil {
		t.Errorf("status on suite C while A is locked: %v", err)
	}
	// The same suite is serialized: a second writer waits for the lock and gives up as a retry. That ErrRetry also
	// shows A held its lock past lock_timeout, so no sleep is needed.
	if _, err := e.propose(7, hoBundle(7, revA, "a2")); !errors.Is(err, store.ErrRetry) {
		t.Errorf("a second writer on suite A: %v, want ErrRetry", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the blocked IssueGrant: %v", err)
	}
}

func TestRunnerUnrepresentableRunID_Denied_PG(t *testing.T) { // INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "x")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a\x00b", "\xff", "run-1\x00"} {
		if _, err := e.open(id); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("Open(%q): %v, want ErrDenied", id, err)
		}
		err := e.hs.RecordOutcome(t.Context(), "runner:asg-1", id, 1, holdout.Outcome{Passed: true})
		if !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("RecordOutcome(%q): %v, want ErrDenied", id, err)
		}
	}
	if _, err := e.open("run-1"); err != nil {
		t.Errorf("the real run still opens: %v", err)
	}
}

func TestHoldoutOwnerPurgedBlobFailsClosed_PG(t *testing.T) { // INT-6
	baseURL(t)
	for name, purge := range map[string][]string{
		"one file row":  {`DELETE FROM holdout_blob_files WHERE ord = 1`},
		"whole set":     {`DELETE FROM holdout_blob_files`, `DELETE FROM holdout_blob_sets`},
		"changed bytes": {`UPDATE holdout_blob_files SET bytes = 'x' WHERE ord = 0`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newHoEnv(t, nil)
			rev := e.active(7, privMarker)
			if _, err := e.grant(rev); err != nil {
				t.Fatal(err)
			}
			adm := admin(t, e.owner)
			for _, q := range purge {
				mustExec(t, adm, q)
			}
			rd, err := e.open("run-1")
			if err == nil || rd != nil {
				t.Fatalf("Open released %v after the blobs were purged (err %v)", rd, err)
			}
			if _, err = e.hs.Read(t.Context(), "qe:7", hoSuite(7), rev); err == nil {
				t.Error("Read succeeded after the blobs were purged")
			}
			// The failed Read is audited as a refusal and never as a success (INT-6, NFR-4).
			denials := chain(t, e.st.Denials(), e.clock.Now)
			if n := countEntries(denials, "holdout.read", "refused"); n != 1 {
				t.Errorf("%d refused holdout.read entries after the failed Read, want 1", n)
			}
			if n := countEntries(denials, "holdout.read", "ok") + countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.read", "ok"); n != 0 {
				t.Errorf("%d holdout.read ok entries for a Read that released nothing", n)
			}
			if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.open", "ok"); n != 0 {
				t.Errorf("%d open ok entries for a call that released nothing", n)
			}
			err = e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
				if st.Runs["run-1"].Attempts[0].Opened {
					t.Error("the attempt was redeemed although nothing was released")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHoldoutPoolCountsAgainstConnectionLimit_PG(t *testing.T) { // INT-6, NFR-4
	baseURL(t)
	owner := newSchema(t)
	const workers, reserved, holdoutConns = 1, 2, 2
	role := newRole(t, workers+reserved+holdoutConns)
	clock := storetest.NewClock()
	st := openAsRole(t, owner, role, clock.Now, func(c *pgstore.Config) {
		c.MaxConns, c.ReservedConns, c.HoldoutConns = workers, reserved, holdoutConns
	})
	// Every connection the role may have is the store's: the holdout pool's are held from Open on.
	if c, err := pgx.Connect(t.Context(), roleURL(t, owner, role)); err == nil {
		_ = c.Close(t.Context())
		t.Error("the role had a connection to spare: the holdout connections were not held")
	}
	err := st.Holdouts().Update(t.Context(), hoSuite(1), func(s *holdout.State, _ holdout.WriteTx) error {
		s.Head = "x"
		return nil
	})
	if err != nil {
		t.Errorf("an update with the role at its limit: %v", err)
	}
	// A role with one connection too few cannot open the store at all.
	owner2 := newSchema(t)
	role2 := newRole(t, workers+reserved+holdoutConns-1)
	migrate(t, owner2, role2)
	_, err = pgstore.Open(t.Context(), pgstore.Config{
		URL: roleURL(t, owner2, role2), Clock: clock.Now, MaxConns: workers, ReservedConns: reserved, HoldoutConns: holdoutConns,
	})
	if err == nil {
		t.Error("Open succeeded although the holdout connections could not be established")
	}
}

// seedHoldout commits a state that has a row in every holdout table, through the legal steps: records are born
// proposed and unopened, then reviewed, attested, granted, opened and given an outcome.
func seedHoldout(t *testing.T, st *pgstore.Store) {
	t.Helper()
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	files := []holdout.File{{Path: "a_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("x")}}
	reviewer := holdout.Author{Principal: "rev", Session: "s2"}
	steps := []func(s *holdout.State, tx holdout.WriteTx) error{
		func(s *holdout.State, tx holdout.WriteTx) error { // propose
			s.Head, s.LastReject = rev, []string{"SC-1"}
			s.Disclosed = map[string]bool{"case-a2": true}
			s.Revisions = map[holdout.Revision]*holdout.RevisionRecord{rev: {
				Revision: rev, Status: holdout.StatusProposed, Author: holdout.Author{Principal: "qe", Session: "s1"}, ProposedAt: at,
				Bundle: holdout.Bundle{Suite: hoSuite(5), IntentRevision: hoIntent, Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Layer: "go", Entry: "case-a"}}},
				Files:  []holdout.FileMeta{{Path: "a_test.go", Mode: 0o644, Kind: holdout.KindTest, Size: 1, SHA256: strings.Repeat("a", 64)}},
			}}
			return tx.PutFiles(rev, files)
		},
		func(s *holdout.State, _ holdout.WriteTx) error { // review and activate
			r := s.Revisions[rev]
			r.Review = &holdout.ReviewRecord{Reviewer: reviewer, Verdict: holdout.VerdictApprove, IntentRevision: hoIntent, At: at}
			r.Status = holdout.StatusActive
			return nil
		},
		func(s *holdout.State, _ holdout.WriteTx) error { // attest, freeze and grant
			r := s.Revisions[rev]
			r.Attestation = &holdout.Attestation{Reviewer: reviewer, Disclosed: map[string]bool{"case-a2": true}, At: at}
			r.Status = holdout.StatusFrozen
			s.Runs = map[string]*holdout.RunState{"run-s": {
				Record:   holdout.RunRecord{RunID: "run-s", Suite: hoSuite(5), SuiteRevision: rev, Assignment: "asg-s"},
				Attempts: []holdout.AttemptState{{Number: 1, Assignment: "asg-s", ExpiresAt: at}},
			}}
			return nil
		},
		func(s *holdout.State, _ holdout.WriteTx) error { // open, abandon and report
			a := &s.Runs["run-s"].Attempts[0]
			a.Opened, a.Session, a.ReportBy, a.Abandoned = true, "s3", at.Add(time.Hour), true
			a.Outcome = &holdout.Outcome{FailedScenarios: []string{"SC-1"}, Symptoms: map[string]holdout.Symptom{"SC-1": holdout.SymptomMismatch}}
			return nil
		},
		func(s *holdout.State, _ holdout.WriteTx) error { // grant a second run
			s.Runs["run-r"] = &holdout.RunState{
				Record:   holdout.RunRecord{RunID: "run-r", Suite: hoSuite(5), SuiteRevision: rev, Assignment: "asg-r"},
				Attempts: []holdout.AttemptState{{Number: 1, Assignment: "asg-r", ExpiresAt: at}},
			}
			return nil
		},
		func(s *holdout.State, _ holdout.WriteTx) error { // release it (a job whose pins differed)
			a := &s.Runs["run-r"].Attempts[0]
			a.Released, a.ReleasedAt = holdout.ReleasePins, at.Add(time.Minute)
			return nil
		},
	}
	for i, step := range steps {
		if err := st.Holdouts().Update(t.Context(), hoSuite(5), step); err != nil {
			t.Fatalf("seed step %d: %v", i, err)
		}
	}
}

// holdoutInsertOnly maps each insert-only holdout table to a column an UPDATE can set.
var holdoutInsertOnly = map[string]string{
	"holdout_revisions": "author_session", "holdout_reviews": "reason", "holdout_attestations": "seq",
	"holdout_disclosures": "case_id", "holdout_runs": "assignment", "holdout_attempts": "number",
	"holdout_redemptions": "session", "holdout_abandonments": "number", "holdout_outcomes": "passed",
	"holdout_outcome_symptoms": "symptom", "holdout_releases": "cause",
}

func holdoutRewriteQueries() []string {
	var qs []string
	for _, t := range slices.Sorted(maps.Keys(holdoutInsertOnly)) {
		c := holdoutInsertOnly[t]
		qs = append(qs, `DELETE FROM `+t, `UPDATE `+t+` SET `+c+` = `+c, `TRUNCATE `+t+` CASCADE`)
	}
	return qs
}

// holdoutTamperQueries are the statements that would switch a protection off: only the owner (or a superuser) can
// run them, so the runtime role must be refused.
func holdoutTamperQueries() []string {
	var qs []string
	for _, t := range slices.Sorted(maps.Keys(holdoutInsertOnly)) {
		qs = append(qs, `ALTER TABLE `+t+` DISABLE TRIGGER USER`, `DROP TRIGGER `+t+`_append_only_row ON `+t)
	}
	return append(qs,
		`ALTER TABLE holdout_revision_status DISABLE TRIGGER holdout_revision_status_guard`,
		`DROP TRIGGER holdout_outcomes_guard ON holdout_outcomes`,
		`CREATE OR REPLACE FUNCTION holdout_status_guard() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$`,
		`ALTER FUNCTION holdout_outcome_guard() RESET search_path`,
		`ALTER TABLE holdout_blob_sets DROP CONSTRAINT holdout_blob_sets_file_count_max`,
		`ALTER TABLE holdout_blob_files DROP CONSTRAINT holdout_blob_files_bytes_max`,
		`ALTER TABLE holdout_blob_files DROP CONSTRAINT holdout_blob_files_path_max`,
		`ALTER TABLE holdout_blob_files DROP CONSTRAINT holdout_blob_files_kind_valid`,
	)
}

func TestHoldoutRuntimeRoleCannotRewrite_PG(t *testing.T) { // INT-6, NFR-4 negative
	baseURL(t)
	e := newHoEnv(t, nil)
	seedHoldout(t, e.st)
	rc := admin(t, e.runURL)
	qs := append(append(holdoutRewriteQueries(), holdoutTamperQueries()...),
		`UPDATE holdout_blob_files SET bytes = '\x00'`, `DELETE FROM holdout_blob_files`, `TRUNCATE holdout_blob_files`,
		`UPDATE holdout_blob_sets SET file_count = 0`, `DELETE FROM holdout_blob_sets`, `TRUNCATE holdout_blob_sets CASCADE`,
		`DELETE FROM holdout_suites`, `TRUNCATE holdout_suites CASCADE`, `DELETE FROM holdout_revision_status`,
		`UPDATE holdout_suites SET repo = 'other'`,
		`UPDATE holdout_revision_status SET status = 'bogus'`, // the CHECK holds even for the one table that may change
		`UPDATE holdout_revision_status SET status = 'stale'`, // frozen-after-failure -> stale is not a legal move (INT-9)
		`ALTER TABLE holdout_blob_files DISABLE TRIGGER USER`,
	)
	for _, q := range qs {
		if _, err := rc.Exec(t.Context(), q); err == nil {
			t.Errorf("runtime role could run: %s", q)
		}
	}
	// What the role may do: make a legal status move, and move a suite's head.
	for _, q := range []string{
		`UPDATE holdout_revision_status SET status = 'superseded'`, `UPDATE holdout_suites SET head = ''`,
	} {
		if _, err := rc.Exec(t.Context(), q); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestHoldoutRefusesUnrepresentableState_PG(t *testing.T) { // NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	ctx := t.Context()
	// Through the store, validation refuses the bundle first.
	bad := hoBundle(7, "", "x")
	bad.Scenarios[0].ScenarioID = "SC-\xff"
	if _, err := e.propose(7, bad); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("a scenario ID with invalid UTF-8: %v", err)
	}
	// Through the raw backend, the state is refused by the backend itself, and by the JSON round trip.
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	mk := func(mut func(*holdout.RevisionRecord)) func(*holdout.State, holdout.WriteTx) error {
		return func(st *holdout.State, _ holdout.WriteTx) error {
			r := &holdout.RevisionRecord{
				Revision: rev, Status: holdout.StatusProposed, ProposedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				Bundle: holdout.Bundle{
					Suite: hoSuite(7), IntentRevision: hoIntent, Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Layer: "go", Entry: "a"}},
					Correction: &holdout.Correction{Replaces: rev, FailedRun: "run", Reason: "ok"},
				},
			}
			mut(r)
			st.Revisions = map[holdout.Revision]*holdout.RevisionRecord{rev: r}
			return nil
		}
	}
	for name, mut := range map[string]func(*holdout.RevisionRecord){
		"correction reason": func(r *holdout.RevisionRecord) { r.Bundle.Correction.Reason = "bad \xff reason" },
		"binding id":        func(r *holdout.RevisionRecord) { r.Bundle.Scenarios[0].ScenarioID = "SC-\xff" },
		"binding entry NUL": func(r *holdout.RevisionRecord) { r.Bundle.Scenarios[0].Entry = "a\x00b" },
		"file meta path":    func(r *holdout.RevisionRecord) { r.Files = []holdout.FileMeta{{Path: "\xff"}} },
	} {
		if err := e.st.Holdouts().Update(ctx, hoSuite(7), mk(mut)); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
	adm := admin(t, e.owner)
	var n int
	if err := adm.QueryRow(ctx, `SELECT (SELECT count(*) FROM holdout_revisions) + (SELECT count(*) FROM holdout_reviews)`).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows stored after refusals: %d %v", n, err)
	}
	if err := adm.QueryRow(ctx, `SELECT count(*) FROM holdout_revisions WHERE bundle::text LIKE '%' || chr(65533) || '%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("a replacement character was stored: %d %v", n, err)
	}
}

func TestHoldoutReadErrorAbortsUpdate_PG(t *testing.T) { // INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	b := e.st.Holdouts()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rev := holdout.Revision("sha256:" + strings.Repeat("2", 64))
	err := b.Update(ctx, hoSuite(7), func(st *holdout.State, tx holdout.WriteTx) error {
		st.Head = rev
		if err := tx.PutFiles(rev, []holdout.File{{Path: "a", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("x")}}); err != nil {
			return err
		}
		cancel()
		if files, ok := tx.Files(rev); ok || files != nil {
			t.Error("a read on a cancelled context returned data")
		}
		return nil // the function ignores the failed read
	})
	if err == nil {
		t.Fatal("the update committed although a read failed")
	}
	err = b.View(t.Context(), hoSuite(7), func(st *holdout.State, tx holdout.ReadTx) error {
		if st.Head != "" {
			t.Error("the head was stored")
		}
		if _, ok := tx.Files(rev); ok {
			t.Error("the blobs were stored")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// lyingBackend forwards to a real backend but makes a transaction's cross-suite lookups answer "free", as if
// another suite committed between the lookup and this commit, so only the commit sees the conflict.
type lyingBackend struct{ holdout.Backend }

func (b lyingBackend) Update(ctx context.Context, suite holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	return b.Backend.Update(ctx, suite, func(st *holdout.State, tx holdout.WriteTx) error {
		return fn(st, lyingTx{tx})
	})
}

type lyingTx struct{ holdout.WriteTx }

func (lyingTx) RunSuite(string) (holdout.SuiteID, bool) { return holdout.SuiteID{}, false }
func (lyingTx) AssignmentBound(string) bool             { return false }

// Append forwards to the real transaction's auditor, so the success entry would commit with the state.
func (t lyingTx) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	a, ok := t.WriteTx.(holdout.Auditor)
	if !ok {
		return audit.Entry{}, errors.New("the transaction is not an Auditor")
	}
	return a.Append(ctx, r)
}

func TestIssueGrantCommitConflictAudited_PG(t *testing.T) { // NFR-4
	baseURL(t)
	for name, second := range map[string]func(*holdout.RunRecord){
		"same run id":     func(r *holdout.RunRecord) { r.Assignment = "asg-2" },
		"same assignment": func(r *holdout.RunRecord) { r.RunID = "run-2" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newHoEnv(t, nil)
			revA := e.active(7, "a")
			if _, err := e.grant(revA); err != nil {
				t.Fatal(err)
			}
			revB := e.active(8, "b")
			log, err := audit.New(e.st.Denials(), e.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			liar, err := holdout.New(holdout.Config{
				AllowNonDurable: true,
				LayerCaps:       holdout.LayerCaps{"go": holdout.MaxScenarios, "go-integration": holdout.MaxScenarios, "cypress": holdout.MaxScenarios},
				Limits:          holdouttest.FixedLimits(holdout.BaseRevisionLimit),
				Halt:            rowHalt{t: t, id: hoInstall}, Backend: lyingBackend{e.st.Holdouts()}, Verifier: hoVerifier{}, Intents: e.intents, Issues: &holdouttest.Issues{}, Audit: log, Clock: e.clock.Now,
				GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			rr := hoRun(revB)
			rr.Suite = hoSuite(8)
			second(&rr)
			if _, err = liar.IssueGrant(t.Context(), "scheduler", rr); !errors.Is(err, holdout.ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
			if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), opIssueGrnt, "ok"); n != 1 {
				t.Errorf("decision chain has %d issue-grant ok entries, want only suite A's", n)
			}
			var refused []audit.Entry
			for _, en := range chain(t, e.st.Denials(), e.clock.Now) {
				if en.Target == opIssueGrnt && en.Outcome == "refused" {
					refused = append(refused, en)
				}
			}
			if len(refused) != 1 || refused[0].Attrs["reason"] != "conflict" {
				t.Errorf("denial chain refused entries = %+v, want exactly one with reason conflict", refused)
			}
		})
	}
}

func TestHoldoutAuditAppendErrorIsSanitized_PG(t *testing.T) { // AGT-2, INT-6
	baseURL(t)
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			if _, err := tx.Append(ctx, hoRecord("holdout.test-holder")); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	_, err := e.propose(7, hoBundle(7, "", "x"))
	close(release)
	if herr := <-done; herr != nil {
		t.Fatalf("holder: %v", herr)
	}
	if !errors.Is(err, store.ErrRetry) {
		t.Fatalf("got %v, want ErrRetry", err)
	}
	if !errors.Is(err, holdout.ErrAudit) {
		t.Errorf("got %v, want ErrAudit", err)
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		t.Error("the driver's PgError is reachable from the error")
	}
	if strings.Contains(err.Error(), "canceling statement") {
		t.Errorf("the error carries the driver's text: %v", err)
	}
	// The failed call is recorded as one entry on the denial chain and left no success entry or state. The suite was
	// never bound, so the entry is the install decision form (outcome denied), not an issue subject (NFR-4, AGT-6).
	if n := countEntries(chain(t, e.st.Denials(), e.clock.Now), "holdout.propose", "denied"); n != 1 {
		t.Errorf("%d holdout.propose denied entries on the denial chain, want 1", n)
	}
	if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.propose", "ok"); n != 0 {
		t.Errorf("%d holdout.propose ok entries on the decision chain, want 0", n)
	}
	verr := e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		if len(st.Revisions) != 0 || st.Head != "" {
			t.Errorf("the failed propose stored a revision: %+v", st)
		}
		return nil
	})
	if verr != nil {
		t.Fatal(verr)
	}
	var blobSets int
	if qerr := admin(t, e.owner).QueryRow(t.Context(), `SELECT count(*) FROM holdout_blob_sets WHERE issue = 7`).Scan(&blobSets); qerr != nil || blobSets != 0 {
		t.Errorf("blob sets stored by the failed propose: %d %v", blobSets, qerr)
	}
}

func TestHoldoutWriteInsideDecisionTxWaitsOnItself_PG(t *testing.T) { // INT-6
	baseURL(t)
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
	var inner error
	err := e.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		if _, aerr := tx.Append(ctx, hoRecord("holdout.test-holder")); aerr != nil {
			return aerr
		}
		_, inner = e.hs.Propose(ctx, "qe:7", hoBundle(7, "", "x"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(inner, store.ErrRetry) {
		t.Errorf("a holdout write inside a decision transaction: %v, want ErrRetry", inner)
	}
}

func TestHoldoutDeniedRoles_PG(t *testing.T) { // INT-6, INT-9, SEC-11
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, privMarker)
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	state := func() (revisions int, opened bool) {
		t.Helper()
		err := e.st.Holdouts().View(ctx, hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
			revisions, opened = len(st.Revisions), st.Runs["run-1"].Attempts[0].Opened
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return revisions, opened
	}
	ops := []string{"holdout.read", "holdout.status", "holdout.propose", "holdout.open"}
	for _, role := range []string{"coder", "pr-reviewer", "customer-ci"} {
		cred := holdout.Credential(role + ":7")
		revsBefore, _ := state()
		beforeDen := chain(t, e.st.Denials(), e.clock.Now)
		beforeOK := chain(t, e.st.Decisions(), e.clock.Now)
		if _, err := e.hs.Read(ctx, cred, hoSuite(7), rev); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s Read: %v, want ErrDenied", role, err)
		}
		if _, err := e.hs.Status(ctx, cred, hoSuite(7)); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s Status: %v, want ErrDenied", role, err)
		}
		if _, err := e.hs.Propose(ctx, cred, hoBundle(7, rev, "x")); !errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s Propose: %v, want ErrDenied", role, err)
		}
		if rd, err := e.hs.Open(ctx, cred, "run-1", 1); !errors.Is(err, holdout.ErrDenied) || rd != nil {
			t.Errorf("%s Open: %v, want ErrDenied and no reader", role, err)
		}
		if revs, opened := state(); revs != revsBefore || opened {
			t.Errorf("%s: revisions %d -> %d, attempt opened %v: a denied write changed the suite", role, revsBefore, revs, opened)
		}
		afterOK := chain(t, e.st.Decisions(), e.clock.Now)
		if len(afterOK) != len(beforeOK) {
			t.Errorf("%s: %d new decision entries, want 0", role, len(afterOK)-len(beforeOK))
		}
		den := chain(t, e.st.Denials(), e.clock.Now)
		for _, op := range ops {
			if d := countEntries(den, op, "denied") - countEntries(beforeDen, op, "denied"); d != 1 {
				t.Errorf("%s: %d new %s denials, want 1", role, d, op)
			}
		}
	}
	// A role that holds the suite's assignment can read it.
	if _, err := e.hs.Read(ctx, "reviewer:7", hoSuite(7), rev); err != nil {
		t.Errorf("reviewer Read: %v", err)
	}
}

func TestHoldoutAttestationSurvivesRestart_PG(t *testing.T) { // INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	ctx := t.Context()
	rev := e.active(7, privMarker)
	attest := func(ids ...string) {
		t.Helper()
		err := e.hs.AttestCoverage(ctx, "reviewer:7", holdout.CoverageRequest{Suite: hoSuite(7), Revision: rev, Disclosed: ids})
		if err != nil {
			t.Fatalf("AttestCoverage(%v): %v", ids, err)
		}
	}
	attest("case-a2")
	attest("case-a2", "case-b2")

	e.restart()

	err := e.st.Holdouts().View(ctx, hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		got := slices.Sorted(maps.Keys(st.Revisions[rev].Attestation.Disclosed))
		if !slices.Equal(got, []string{"case-a2", "case-b2"}) {
			t.Errorf("the stored attestation discloses %v, want the second attestation's [case-a2 case-b2]", got)
		}
		if !slices.Equal(slices.Sorted(maps.Keys(st.Disclosed)), []string{"case-a2", "case-b2"}) {
			t.Errorf("the suite's disclosed set is %v", slices.Sorted(maps.Keys(st.Disclosed)))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Eligibility needs an attestation covering every disclosure, so it shows the second one was kept.
	if st, serr := e.hs.Status(ctx, "qe:7", hoSuite(7)); serr != nil || !st.Eligible {
		t.Errorf("status after restart: %+v, %v; want eligible", st, serr)
	}
	rep, err := e.hs.LeakCheck(ctx, "qe:7", holdout.LeakRequest{
		Suite: hoSuite(7), Revision: rev,
		Files: []holdout.PublicFile{{Path: "public/copy_test.go", Bytes: []byte("package a // " + privMarker)}},
	})
	if err != nil || len(rep.Findings) != 1 || rep.Findings[0].Kind != holdout.LeakFileCopy {
		t.Errorf("LeakCheck after restart: %+v, %v; want one file-copy finding", rep, err)
	}
}

func TestHoldoutOpenAuditFailureReleasesNothing_PG(t *testing.T) { // INT-6, NFR-4
	baseURL(t)
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
	rev := e.active(7, privMarker)
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			if _, err := tx.Append(ctx, hoRecord("holdout.test-holder")); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	rd, err := e.open("run-1")
	if !errors.Is(err, store.ErrRetry) || rd != nil {
		t.Errorf("Open while the decision chain is locked: %v (reader %v), want ErrRetry and no reader", err, rd)
	}
	verr := e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		if st.Runs["run-1"].Attempts[0].Opened {
			t.Error("the attempt was redeemed although the audit append failed")
		}
		return nil
	})
	close(release)
	if herr := <-done; herr != nil {
		t.Fatalf("holder: %v", herr)
	}
	if verr != nil {
		t.Fatal(verr)
	}
	if n := countEntries(chain(t, e.st.Decisions(), e.clock.Now), "holdout.open", "ok"); n != 0 {
		t.Errorf("%d open ok entries for a call that released nothing", n)
	}
	if rd, err = e.open("run-1"); err != nil || rd == nil {
		t.Errorf("Open after the holder released: %v", err)
	}
}

// holdDecisionChain holds the decision-chain lock until the returned func is called, which waits for the holder.
// A cleanup also releases and waits, so a subtest that fails before unlock cannot leak the pooled connection, and a
// holder that fails before it holds the lock fails the test at once instead of hanging the cleanup.
func holdDecisionChain(t *testing.T, e *hoEnv) (unlock func()) {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			if _, err := tx.Append(ctx, hoRecord("holdout.test-holder")); err != nil {
				return err
			}
			close(held)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		})
	}()
	var once sync.Once
	var herr error
	finish := func() error {
		once.Do(func() {
			close(release)
			herr = <-done
		})
		return herr
	}
	t.Cleanup(func() { _ = finish() })
	select {
	case <-held:
	case err := <-done:
		// The select drained done, so mark the result consumed before failing: the cleanup's finish must not
		// wait for a second value that never comes.
		once.Do(func() { herr = err; close(release) })
		t.Fatalf("holder ended before it held the lock: %v", err)
	}
	return func() {
		t.Helper()
		if err := finish(); err != nil {
			t.Fatalf("holder: %v", err)
		}
	}
}

// TestHoldoutProposeReviewAuditFailureStoresNothing_PG is the commit-time append failure for the two writes that
// store state: the transaction's success entry cannot commit while another writer holds the decision-chain lock,
// so the write fails and leaves neither state nor a success entry. The shared suite only covers a failed Append
// that stages, which is all PostgreSQL's transaction auditor does before commit.
func TestHoldoutProposeReviewAuditFailureStoresNothing_PG(t *testing.T) { // INT-6, NFR-4
	baseURL(t)
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
	state := func(t *testing.T) (head holdout.Revision, revisions int, status holdout.Status) {
		t.Helper()
		err := e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
			head, revisions = st.Head, len(st.Revisions)
			if r := st.Revisions[st.Head]; r != nil {
				status = r.Status
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return head, revisions, status
	}
	okEntries := func(t *testing.T, target string) int {
		t.Helper()
		return countEntries(chain(t, e.st.Decisions(), e.clock.Now), target, "ok")
	}

	t.Run("Propose", func(t *testing.T) {
		unlock := holdDecisionChain(t, e)
		rev, err := e.propose(7, hoBundle(7, "", privMarker))
		if !errors.Is(err, holdout.ErrAudit) || !errors.Is(err, store.ErrRetry) || rev != "" {
			t.Errorf("Propose while the decision chain is locked: %q, %v; want ErrAudit and ErrRetry and no revision", rev, err)
		}
		head, revisions, _ := state(t)
		unlock()
		if head != "" || revisions != 0 {
			t.Errorf("the suite holds head %q and %d revisions after a failed Propose, want none", head, revisions)
		}
		if n := okEntries(t, "holdout.propose"); n != 0 {
			t.Errorf("%d propose ok entries for a call that stored nothing", n)
		}
	})

	// Propose now succeeds, and Review fails under the same lock.
	rev, err := e.propose(7, hoBundle(7, "", privMarker))
	if err != nil {
		t.Fatalf("Propose after the holder released: %v", err)
	}
	if n := okEntries(t, "holdout.propose"); n != 1 {
		t.Fatalf("%d propose ok entries after the retry, want 1", n)
	}
	t.Run("Review", func(t *testing.T) {
		unlock := holdDecisionChain(t, e)
		if rerr := e.approve(7, rev); !errors.Is(rerr, holdout.ErrAudit) || !errors.Is(rerr, store.ErrRetry) {
			t.Errorf("Review while the decision chain is locked: %v; want ErrAudit and ErrRetry", rerr)
		}
		head, _, status := state(t)
		unlock()
		if head != rev || status != holdout.StatusProposed {
			t.Errorf("after a failed Review the head is %q with status %q, want %q proposed", head, status, rev)
		}
		if n := okEntries(t, "holdout.review"); n != 0 {
			t.Errorf("%d review ok entries for a call that stored nothing", n)
		}
	})
	if err = e.approve(7, rev); err != nil {
		t.Fatalf("Review after the holder released: %v", err)
	}
	if _, _, status := state(t); status != holdout.StatusActive {
		t.Errorf("status after the retried Review is %q, want active", status)
	}
}

func TestHoldoutSuiteIssueRange_PG(t *testing.T) { // NFR-4, INT-6
	baseURL(t)
	e := newHoEnv(t, nil)
	ctx := t.Context()
	huge := holdout.SuiteID{Repo: hoRepo, Issue: math.MaxInt32 + 1}
	if _, err := e.hs.Status(ctx, "scheduler", huge); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("Status: got %v, want ErrInvalid", err)
	}
	rr := hoRun("sha256:" + holdout.Revision(strings.Repeat("1", 64)))
	rr.Suite = huge
	if _, err := e.hs.IssueGrant(ctx, "scheduler", rr); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("IssueGrant: got %v, want ErrInvalid", err)
	}
	if _, err := e.hs.LeakCheck(ctx, "qe-huge", holdout.LeakRequest{Suite: huge, Revision: "sha256:" + holdout.Revision(strings.Repeat("1", 64))}); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("LeakCheck: got %v, want ErrInvalid", err) // INT-7
	}
	verr := e.st.Holdouts().View(ctx, huge, func(*holdout.State, holdout.ReadTx) error { return nil })
	if !errors.Is(verr, holdout.ErrInvalid) || strings.Contains(verr.Error(), "database error") {
		t.Errorf("View: got %v, want ErrInvalid without a database error", verr)
	}
	den := chain(t, e.st.Denials(), e.clock.Now)
	dec := chain(t, e.st.Decisions(), e.clock.Now)
	for _, op := range []string{"holdout.status", opIssueGrnt, "holdout.leak-check"} {
		var n int
		for i := range den {
			if den[i].Target == op {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: %d entries on the denial chain, want 1", op, n)
		}
		if countEntries(dec, op, "ok") != 0 {
			t.Errorf("%s: an ok entry on the decision chain", op)
		}
	}
}

func TestHoldoutPoolNotStarvedBySuiteWaiters_PG(t *testing.T) { // INT-6
	baseURL(t)
	// Two holdout connections: without the in-process gate, A's holder and one queued A writer would take both, and
	// every other suite would wait for a connection.
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout, c.HoldoutConns = 500*time.Millisecond, 2 })
	revA := e.active(7, "a")
	e.active(9, "c")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.intents.setHook(func(_ context.Context, s holdout.SuiteID) {
		if s == hoSuite(7) {
			once.Do(func() { close(started) })
			<-release
		}
	})
	holder := make(chan error, 1)
	go func() {
		_, err := e.grant(revA)
		holder <- err
	}()
	<-started

	const waiters = 3
	errs := make(chan error, waiters)
	for i := range waiters {
		go func() {
			_, err := e.propose(7, hoBundle(7, revA, "a"+strconv.Itoa(i)))
			errs <- err
		}()
	}
	// Other suites keep a connection while A's writers queue.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := e.hs.Status(ctx, "qe:9", hoSuite(9)); err != nil {
		t.Errorf("status on suite C while A's writers queue: %v", err)
	}
	if _, err := e.propose(8, hoBundle(8, "", "b")); err != nil {
		t.Errorf("propose on suite B while A's writers queue: %v", err)
	}
	for range waiters {
		if err := <-errs; !errors.Is(err, store.ErrRetry) {
			t.Errorf("a queued writer on suite A: %v, want ErrRetry", err)
		}
	}
	close(release)
	if err := <-holder; err != nil {
		t.Fatalf("the holder's IssueGrant: %v", err)
	}
}

// TestHoldoutPoolSuppressesParameters_PG pins the holdout pool's log_parameter_max_length_on_error=0, so a failed
// statement never logs a private parameter, while the other pools keep the server default (AGT-2, INT-6).
func TestHoldoutPoolSuppressesParameters_PG(t *testing.T) {
	baseURL(t)
	e := newHoEnv(t, nil)
	// PostgreSQL's own default is already 0, so give the database a non-zero setting for the pools to override or
	// not, then reconnect.
	mustExec(t, admin(t, e.owner), `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET log_parameter_max_length_on_error = 64', current_database()); END $$`)
	e.restart()
	show := func(pool *pgxpool.Pool) string {
		var v string
		if err := pool.QueryRow(t.Context(), `SHOW log_parameter_max_length_on_error`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := show(e.st.HoldoutPool()); got != "0" {
		t.Errorf("holdout pool: log_parameter_max_length_on_error = %q, want 0", got)
	}
	if got := show(e.st.WorkerPool()); got != "64B" {
		t.Errorf("worker pool: log_parameter_max_length_on_error = %q, want the database setting 64B", got)
	}
}

// holdoutSymptomRun grants, opens and records a failure with the symptoms on run-1 of suite 7.
func holdoutSymptomRun(t *testing.T, e *hoEnv, symptoms map[string]holdout.Symptom) {
	t.Helper()
	rev := e.active(7, privMarker)
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	if _, err := e.open("run-1"); err != nil {
		t.Fatal(err)
	}
	failed := slices.Sorted(maps.Keys(symptoms))
	if err := e.hs.RecordOutcome(t.Context(), "runner:asg-1", "run-1", 1, holdout.Outcome{FailedScenarios: failed, Symptoms: symptoms}); err != nil {
		t.Fatal(err)
	}
}

func (e *hoEnv) outcomeOfRun1() *holdout.Outcome {
	e.t.Helper()
	var got *holdout.Outcome
	if err := e.st.Holdouts().View(e.t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		got = st.Runs["run-1"].Attempts[0].Outcome
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return got
}

// TestHoldoutSymptomsRoundTrip_PG: the public symptoms of an outcome are stored with it and read back across a restart
// (PIP-15).
func TestHoldoutSymptomsRoundTrip_PG(t *testing.T) { // PIP-15, NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	want := map[string]holdout.Symptom{"SC-1": holdout.SymptomMismatch, "SC-2": holdout.SymptomNotRun}
	holdoutSymptomRun(t, e, want)
	e.restart()
	if got := e.outcomeOfRun1(); got == nil || cmp.Diff(want, got.Symptoms) != "" {
		t.Errorf("symptoms after restart = %+v, want %v", got, want)
	}
}

// TestHoldoutLegacyOutcome_PG: an outcome stored before migration 0012 (no symptom rows) still loads, and a later
// update of the suite still commits.
func TestHoldoutLegacyOutcome_PG(t *testing.T) { // PIP-15, NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	holdoutSymptomRun(t, e, map[string]holdout.Symptom{"SC-1": holdout.SymptomError})
	// What a pre-0012 database holds: the outcome and no symptom rows.
	oc := admin(t, e.owner)
	mustExec(t, oc, `ALTER TABLE holdout_outcome_symptoms DISABLE TRIGGER USER`)
	mustExec(t, oc, `DELETE FROM holdout_outcome_symptoms`)
	mustExec(t, oc, `ALTER TABLE holdout_outcome_symptoms ENABLE ALWAYS TRIGGER holdout_outcome_symptoms_append_only_row`)
	mustExec(t, oc, `ALTER TABLE holdout_outcome_symptoms ENABLE ALWAYS TRIGGER holdout_outcome_symptoms_append_only_stmt`)
	e.restart()
	got := e.outcomeOfRun1()
	if got == nil || len(got.Symptoms) != 0 || !slices.Equal(got.FailedScenarios, []string{"SC-1"}) {
		t.Fatalf("legacy outcome = %+v", got)
	}
	err := e.st.Holdouts().Update(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.WriteTx) error {
		st.LastReject = []string{"SC-2"} // any legal change must still commit
		return nil
	})
	if err != nil {
		t.Fatalf("update over a legacy outcome: %v", err)
	}
}

// TestHoldoutSymptomsInsertOnly_PG: the symptom table is insert-only for the runtime role (NFR-4).
func TestHoldoutSymptomsInsertOnly_PG(t *testing.T) { // PIP-15, NFR-4
	baseURL(t)
	e := newHoEnv(t, nil)
	holdoutSymptomRun(t, e, map[string]holdout.Symptom{"SC-1": holdout.SymptomTimeout})
	rc := admin(t, e.runURL)
	for _, q := range []string{
		`UPDATE holdout_outcome_symptoms SET symptom = 'timeout'`, `DELETE FROM holdout_outcome_symptoms`,
		`TRUNCATE holdout_outcome_symptoms`, `ALTER TABLE holdout_outcome_symptoms DISABLE TRIGGER USER`,
	} {
		if _, err := rc.Exec(t.Context(), q); err == nil {
			t.Errorf("%s was accepted", q)
		}
	}
}

// holdoutReleasedRun stores run-1 of suite 7 with three released attempts: an unopened one released pins, an opened
// one released fenced and an opened one released unavailable. It returns the release time.
func holdoutReleasedRun(t *testing.T, e *hoEnv) time.Time {
	t.Helper()
	rev := e.active(7, privMarker)
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 30, 12, 0, 0, 123456000, time.UTC)
	steps := []func(st *holdout.State, tx holdout.WriteTx) error{
		func(st *holdout.State, _ holdout.WriteTx) error {
			a := &st.Runs["run-1"].Attempts[0]
			a.Released, a.ReleasedAt = holdout.ReleasePins, at
			return nil
		},
		func(st *holdout.State, _ holdout.WriteTx) error {
			run := st.Runs["run-1"]
			run.Attempts = append(run.Attempts,
				holdout.AttemptState{Number: 2, Assignment: "asg-2", ExpiresAt: at.Add(time.Hour)},
				holdout.AttemptState{Number: 3, Assignment: "asg-3", ExpiresAt: at.Add(time.Hour)})
			return nil
		},
		func(st *holdout.State, _ holdout.WriteTx) error {
			run := st.Runs["run-1"]
			for i := range 2 {
				a := &run.Attempts[i+1]
				a.Opened, a.Session, a.ReportBy = true, "s-"+a.Assignment, at.Add(time.Hour)
			}
			return nil
		},
		func(st *holdout.State, _ holdout.WriteTx) error { // an attempt is never opened and released in one write
			run := st.Runs["run-1"]
			for i, c := range []holdout.ReleaseCause{holdout.ReleaseFenced, holdout.ReleaseUnavailable} {
				a := &run.Attempts[i+1]
				a.Released, a.ReleasedAt = c, at.Add(time.Duration(i+1)*time.Minute)
			}
			return nil
		},
	}
	for i, step := range steps {
		if err := e.st.Holdouts().Update(t.Context(), hoSuite(7), step); err != nil {
			t.Fatalf("release step %d: %v", i, err)
		}
	}
	return at
}

// TestHoldoutPG_ReleaseRoundTrip: every release cause is stored with its time and read back across a restart
// (PIP-15, P6).
func TestHoldoutPG_ReleaseRoundTrip(t *testing.T) { // PIP-15, P6
	baseURL(t)
	e := newHoEnv(t, nil)
	at := holdoutReleasedRun(t, e)
	e.restart()
	want := []struct {
		cause holdout.ReleaseCause
		at    time.Time
	}{{holdout.ReleasePins, at}, {holdout.ReleaseFenced, at.Add(time.Minute)}, {holdout.ReleaseUnavailable, at.Add(2 * time.Minute)}}
	err := e.st.Holdouts().View(t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		got := st.Runs["run-1"].Attempts
		if len(got) != len(want) {
			t.Fatalf("attempts = %d, want %d", len(got), len(want))
		}
		for i, w := range want {
			if got[i].Released != w.cause || !got[i].ReleasedAt.Equal(w.at) {
				t.Errorf("attempt %d released %q at %v, want %q at %v", i+1, got[i].Released, got[i].ReleasedAt, w.cause, w.at)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestHoldoutPG_ReleasesAppendOnly: the release table is insert-only, even for the table owner's statements the
// runtime role can run (PIP-15, SEC-6).
func TestHoldoutPG_ReleasesAppendOnly(t *testing.T) { // PIP-15, SEC-6
	baseURL(t)
	e := newHoEnv(t, nil)
	holdoutReleasedRun(t, e)
	rc := admin(t, e.runURL)
	for _, q := range []string{
		`UPDATE holdout_releases SET cause = 'fenced'`, `DELETE FROM holdout_releases`, `TRUNCATE holdout_releases`,
		`ALTER TABLE holdout_releases DISABLE TRIGGER USER`,
	} {
		if _, err := rc.Exec(t.Context(), q); err == nil {
			t.Errorf("%s was accepted", q)
		}
	}
	oc := admin(t, e.owner)
	for _, q := range []string{`UPDATE holdout_releases SET cause = 'fenced'`, `DELETE FROM holdout_releases`, `TRUNCATE holdout_releases`} {
		if _, err := oc.Exec(t.Context(), q); err == nil {
			t.Errorf("%s was accepted for the owner", q)
		}
	}
}

// The suite's limit comes from the control-plane row through the main pool while the holdout pool holds the suite's
// transaction. The pool order is always the holdout pool, then the main pool, never the reverse.
func TestHoldoutSuiteCapLimits_PG(t *testing.T) { // PIP-15, INT-9
	e := newHoEnv(t, nil)
	limits, err := suitecap.NewLimits(e.st)
	if err != nil {
		t.Fatal(err)
	}
	e.limits = limits
	e.hs = e.build(e.st)
	ctx := t.Context()
	const issue = 7
	suite := hoSuite(issue)
	for i := range holdout.BaseRevisionLimit {
		rev, perr := e.propose(issue, hoBundle(issue, "", "fill "+strconv.Itoa(i)))
		if perr != nil {
			t.Fatalf("propose %d: %v", i, perr)
		}
		if _, rerr := e.hs.Review(ctx, "reviewer:7", holdout.ReviewRequest{
			Suite: suite, Revision: rev, IntentRevision: hoIntent, Verdict: holdout.VerdictReject, Mismatched: []string{"SC-1"}, Reason: "no",
		}); rerr != nil {
			t.Fatalf("reject %d: %v", i, rerr)
		}
	}
	if _, err = e.propose(issue, hoBundle(issue, "", "over")); !errors.Is(err, holdout.ErrLimit) {
		t.Fatalf("propose at the limit: %v, want ErrLimit", err)
	}
	st, err := e.hs.Status(ctx, "scheduler", suite)
	if err != nil || !st.AtLimit || st.Limit != holdout.BaseRevisionLimit {
		t.Fatalf("status = %+v, %v; want at the limit of %d", st, err, holdout.BaseRevisionLimit)
	}
	// Raise the cap row as the Raiser does.
	err = e.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		cur, held, gerr := suitecap.Get(ctx, tx, suite)
		if gerr != nil {
			return gerr
		}
		next, rerr := cur.Raised("decision-1", 1, e.clock.Now())
		if rerr != nil {
			return rerr
		}
		return suitecap.Put(ctx, tx, suite, next, held)
	})
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	if _, err = e.propose(issue, hoBundle(issue, "", "after the raise")); err != nil {
		t.Fatalf("propose after the raise: %v", err)
	}
	want := holdout.BaseRevisionLimit + holdout.RevisionRaiseStep
	st, err = e.hs.Status(ctx, "scheduler", suite)
	if err != nil || st.Limit != want || st.AtLimit {
		t.Fatalf("status = %+v, %v; want limit %d and below it", st, err, want)
	}
}
