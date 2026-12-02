// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

type durableWrap struct{ holdout.Backend }

func (durableWrap) Durable() {}

// recordingAudit records every append in memory.
type recordingAudit struct {
	mu   sync.Mutex
	recs []audit.Record
}

func (r *recordingAudit) Append(_ context.Context, rec audit.Record) (audit.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, rec)
	return audit.Entry{}, nil
}

func (r *recordingAudit) count(target, outcome string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for i := range r.recs {
		if r.recs[i].Target == target && r.recs[i].Outcome == outcome {
			n++
		}
	}
	return n
}

var errCommit = errors.New("commit failed")

// txAuditBackend gives its WriteTx an Auditor whose appends commit with the state, and can fail the commit after fn.
type txAuditBackend struct {
	holdout.Backend
	mu         sync.Mutex
	failCommit bool
	failWith   error // returned instead of errCommit when set
	committed  []audit.Record
}

type txAuditor struct {
	holdout.WriteTx
	pending *[]audit.Record
}

func (a txAuditor) Append(_ context.Context, r audit.Record) (audit.Entry, error) {
	*a.pending = append(*a.pending, r)
	return audit.Entry{}, nil
}

func (b *txAuditBackend) Update(ctx context.Context, s holdout.SuiteID, fn func(*holdout.State, holdout.WriteTx) error) error {
	var pending []audit.Record
	err := b.Backend.Update(ctx, s, func(st *holdout.State, tx holdout.WriteTx) error {
		if ferr := fn(st, txAuditor{tx, &pending}); ferr != nil {
			return ferr
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.failCommit {
			if b.failWith != nil {
				return b.failWith
			}
			return errCommit
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.committed = append(b.committed, pending...)
	return nil
}

func (b *txAuditBackend) committedCount(target string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for i := range b.committed {
		if b.committed[i].Target == target && b.committed[i].Outcome == "ok" {
			n++
		}
	}
	return n
}

func (b *txAuditBackend) setFail(v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failCommit = v
}

func (s scenarios) runAuditFlushedOnlyOnCommit(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	rec := &recordingAudit{}
	tb := &txAuditBackend{Backend: e.raw}
	st, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: tb, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: rec,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	first, err := st.Propose(ctx, "qe", bundle("", intentV1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Review(ctx, credReviewer, holdout.ReviewRequest{Suite: suite, Revision: first, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatal(err)
	}
	// With a transaction auditor the entries go there and never to the configured auditor.
	if tb.committedCount("holdout.propose") != 1 || tb.committedCount("holdout.review") != 1 {
		t.Errorf("transaction auditor: propose=%d review=%d, want 1 and 1", tb.committedCount("holdout.propose"), tb.committedCount("holdout.review"))
	}
	if n := len(rec.recs); n != 0 {
		t.Errorf("the configured auditor got %d entries although the transaction has one", n)
	}

	// A commit that fails after fn leaves no success entry anywhere.
	tb.setFail(true)
	if _, err = st.IssueGrant(ctx, credScheduler, runRecord(first, run1, asg1)); !errors.Is(err, errCommit) {
		t.Fatalf("IssueGrant with a failing commit: %v", err)
	}
	if _, err = st.Propose(ctx, "qe", e.successor(first, "next")); !errors.Is(err, errCommit) {
		t.Fatalf("Propose with a failing commit: %v", err)
	}
	if tb.committedCount("holdout.issue-grant") != 0 || tb.committedCount("holdout.propose") != 1 || rec.count("holdout.issue-grant", "ok") != 0 {
		t.Error("a failed commit left a success entry")
	}
	tb.setFail(false)
	if _, err = st.IssueGrant(ctx, credScheduler, runRecord(first, run1, asg1)); err != nil {
		t.Fatal(err)
	}
	if tb.committedCount("holdout.issue-grant") != 1 {
		t.Errorf("issue-grant entries = %d, want 1", tb.committedCount("holdout.issue-grant"))
	}
}

func (s scenarios) runCommitConflictIsAudited(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	rec := &recordingAudit{}
	tb := &txAuditBackend{Backend: e.raw}
	st, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: tb, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: rec,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	first, err := st.Propose(ctx, "qe", bundle("", intentV1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Review(ctx, credReviewer, holdout.ReviewRequest{Suite: suite, Revision: first, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatal(err)
	}
	tb.mu.Lock()
	tb.failCommit, tb.failWith = true, fmt.Errorf("run is taken: %w", holdout.ErrConflict)
	tb.mu.Unlock()
	if _, err = st.IssueGrant(ctx, credScheduler, runRecord(first, run1, asg1)); !errors.Is(err, holdout.ErrConflict) {
		t.Fatalf("IssueGrant: %v, want ErrConflict", err)
	}
	if tb.committedCount("holdout.issue-grant") != 0 {
		t.Error("a conflicting commit left a success entry")
	}
	if n := rec.count("holdout.issue-grant", outcomeRefused); n != 1 {
		t.Errorf("refused entries = %d, want 1", n)
	}
}

func (s scenarios) runAuditFlushWithoutTxAuditor(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	rec := &recordingAudit{}
	s2, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: plainBackend{Backend: e.raw}, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: rec,
		Clock: func() time.Time { return *e.now }, MaxRunDuration: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s2.Propose(t.Context(), "qe", bundle("", intentV1)); err != nil {
		t.Fatal(err)
	}
	if rec.count("holdout.propose", "ok") != 1 {
		t.Error("a backend without a transaction auditor must use the configured one")
	}
}

// orderLog is a shared, ordered event log.
type orderLog struct {
	mu sync.Mutex
	ev []string
}

func (l *orderLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ev = append(l.ev, s)
}

type orderIntents struct {
	inner holdout.IntentSource
	log   *orderLog
}

func (o orderIntents) Current(ctx context.Context, s holdout.SuiteID) (holdout.IntentState, error) {
	st, err := o.inner.Current(ctx, s)
	o.log.add("intent")
	return st, err
}

type orderAudit struct{ log *orderLog }

func (o orderAudit) Append(_ context.Context, r audit.Record) (audit.Entry, error) {
	o.log.add("audit:" + r.Target)
	return audit.Entry{}, nil
}

func (s scenarios) approveAbandonedEntryFlushedAfterIntentLookup(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	a := e.active()
	e.grant(a, run1, asg1)
	if _, err := e.store.Open(e.ctx(), credRunnerA, run1, 1); err != nil {
		t.Fatal(err)
	}
	next := e.propose(e.successor(a, "next"))
	*e.now = e.now.Add(30 * time.Minute) // the attempt is past its report deadline
	log := &orderLog{}
	st, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: plainBackend{Backend: e.backend}, Verifier: fakeVerifier{m: workloads}, Intents: orderIntents{e.intents, log}, Issues: e.issues, Audit: orderAudit{log},
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Review(e.ctx(), credReviewer, holdout.ReviewRequest{Suite: suite, Revision: next, IntentRevision: intentV1, Verdict: holdout.VerdictApprove})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(log.ev, "audit:holdout.abandoned")
	j := slices.Index(log.ev, "intent")
	if i < 0 || j < 0 || j > i {
		t.Fatalf("the abandoned entry must follow the intent lookup: %v", log.ev)
	}
	if k := slices.Index(log.ev, "audit:holdout.review"); k < i {
		t.Errorf("entries out of order: %v", log.ev)
	}
}

// failUpdateBackend fails every Update with err.
type failUpdateBackend struct {
	holdout.Backend
	err error
}

func (b failUpdateBackend) Update(context.Context, holdout.SuiteID, func(*holdout.State, holdout.WriteTx) error) error {
	return b.err
}

// failViewBackend fails every View with err.
type failViewBackend struct {
	holdout.Backend
	err error
}

func (b failViewBackend) View(context.Context, holdout.SuiteID, func(*holdout.State, holdout.ReadTx) error) error {
	return b.err
}

// deniedFor returns the denied entries for target, in their order within one chain. Filtering by target keeps a
// scenario from indexing the tail of a backend's combined, per-chain-ordered entries.
func deniedFor(entries []audit.Entry, target string) []audit.Entry {
	var out []audit.Entry
	for i := range entries {
		if entries[i].Target == target && entries[i].Outcome == outcomeDenied {
			out = append(out, entries[i])
		}
	}
	return out
}

// reasonsOf returns the reason of every entry for target with the given outcome (refused or denied).
func reasonsOf(entries []audit.Entry, target, outcome string) []string {
	var out []string
	for i := range entries {
		en := &entries[i]
		if en.Target != target || en.Outcome != outcome {
			continue
		}
		if en.Decision != nil {
			out = append(out, en.Decision.Reason)
		} else {
			out = append(out, en.Attrs["reason"])
		}
	}
	return out
}

func (s scenarios) updateFailureIsAudited(t *testing.T) { // NFR-4
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		reason string
	}{
		{"invalid", fmt.Errorf("bad: %w", holdout.ErrInvalid), "invalid"},
		{namePlainError, errors.New("database down"), reasonError},
		{reasonRetry, fmt.Errorf("busy: %w", store.ErrRetry), reasonRetry},
		{reasonAudit, fmt.Errorf("append: %w", holdout.ErrAudit), reasonAudit},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			st := e.storeOn(e.wrap(failUpdateBackend{Backend: e.backend, err: c.err}))
			if _, err := st.Propose(e.ctx(), "qe", bundle("", intentV1)); !errors.Is(err, c.err) {
				t.Fatalf("Propose: got %v, want %v", err, c.err)
			}
			if got := reasonsOf(e.entries(), "holdout.propose", outcomeDenied); !slices.Equal(got, []string{c.reason}) {
				t.Errorf("denied reasons = %v, want [%s]", got, c.reason)
			}
		})
	}
}

func (s scenarios) runnerUpdateFailureIsAudited(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	e.grant(e.active(), run1, asg1)
	st := e.storeOn(e.wrap(failUpdateBackend{Backend: e.backend, err: fmt.Errorf("busy: %w", store.ErrRetry)}))
	if _, err := st.Open(e.ctx(), credRunnerA, run1, 1); !errors.Is(err, store.ErrRetry) {
		t.Fatalf("Open: %v", err)
	}
	if got := reasonsOf(e.entries(), targetOpen, outcomeDenied); !slices.Equal(got, []string{reasonRetry}) {
		t.Errorf("denied reasons = %v, want [retry]", got)
	}
}

func (s scenarios) statusSuiteIssueRange(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	e := newEnv(t, s.nb)
	before := e.backend.calls.Load()
	huge := holdout.SuiteID{Repo: repo, Issue: math.MaxInt32 + 1}
	if _, err := e.store.Status(e.ctx(), credScheduler, huge); !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("Status: got %v, want ErrInvalid", err)
	}
	if n := e.backend.calls.Load() - before; n != 0 {
		t.Errorf("backend calls = %d, want 0", n)
	}
	var n int
	allEntries := e.entries()
	for i := range allEntries {
		en := &allEntries[i]
		if en.Target == "holdout.status" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("status entries = %d, want 1", n)
	}
}

// liveCtxAudit fails an append whose ctx is already done, as the production audit chain would.
type liveCtxAudit struct {
	inner holdout.Auditor
	mu    sync.Mutex
	saw   int
}

func (l *liveCtxAudit) Append(ctx context.Context, r audit.Record) (audit.Entry, error) {
	if err := ctx.Err(); err != nil {
		return audit.Entry{}, err
	}
	l.mu.Lock()
	l.saw++
	l.mu.Unlock()
	return l.inner.Append(ctx, r)
}

func (s scenarios) auditSurvivesCancelledCaller(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t, s.nb)
	la := &liveCtxAudit{inner: e.audit}
	st, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       LayerCaps(), Limits: FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: e.backend, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Issues: e.issues, Audit: la,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(t.Context())
	cancel()

	read := func() []audit.Entry {
		t.Helper()
		return e.entries()
	}

	// A refused write.
	if _, err := st.Propose(cctx, "qe", bundle("", intentV1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Propose err = %v, want context.Canceled", err)
	}
	got := 0
	allEntries := read()
	for i := range allEntries {
		en := &allEntries[i]
		if en.Target == "holdout.propose" {
			got++
		}
	}
	if got != 1 || la.saw != 1 {
		t.Fatalf("propose entries = %d, live appends = %d; want 1 and 1", got, la.saw)
	}

	// A denied read.
	before := len(deniedFor(read(), targetRead))
	totalBefore := len(read())
	if _, err := st.Read(cctx, credCoder, suite, ""); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("Read err = %v, want ErrDenied", err)
	}
	if after := len(deniedFor(read(), targetRead)); after != before+1 {
		t.Fatalf("holdout.read denials %d -> %d; want one new denial", before, after)
	}
	if after := len(read()); after != totalBefore+1 {
		t.Fatalf("audit entries %d -> %d; want exactly one new entry", totalBefore, after)
	}
}

func (s scenarios) viewFailureIsAudited(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		reason string
	}{
		{namePlainError, errors.New("database down"), reasonError},
		{reasonRetry, fmt.Errorf("busy: %w", store.ErrRetry), reasonRetry},
		{reasonAudit, fmt.Errorf("append: %w", holdout.ErrAudit), reasonAudit},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			rev := e.active()
			e.grant(rev, run1, asg1)
			st := e.storeOn(e.wrap(failViewBackend{Backend: e.backend, err: c.err}))
			ops := []struct {
				target string
				call   func() error
			}{
				{targetRead, func() error { _, err := st.Read(e.ctx(), "qe", suite, rev); return err }},
				{targetStatus, func() error { _, err := st.Status(e.ctx(), credScheduler, suite); return err }},
				{targetLeakCheck, func() error {
					_, err := st.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
						Suite: suite, Revision: rev,
						Files: []holdout.PublicFile{{Path: publicFile, Bytes: []byte("package a")}},
					})
					return err
				}},
				{targetRunResultFull, func() error { _, err := st.RunResult(e.ctx(), credScheduler, run1); return err }},
			}
			for _, op := range ops {
				err := op.call()
				if !errors.Is(err, c.err) || errors.Is(err, holdout.ErrDenied) {
					t.Errorf("%s: got %v, want the backend error and not ErrDenied", op.target, err)
				}
				// The backend failed before the suite's state was read, so the entry has no bound node to name: it is the
				// install decision form, and the suite it was about is an attribute (NFR-4, AGT-6).
				if got := reasonsOf(e.entries(), op.target, outcomeDenied); !slices.Equal(got, []string{c.reason}) {
					t.Errorf("%s denied reasons = %v, want [%s]", op.target, got, c.reason)
				}
				if got := reasonsOf(e.entries(), op.target, outcomeRefused); len(got) != 0 {
					t.Errorf("%s refused reasons = %v, want none", op.target, got)
				}
				e.checkNoIssueSubject(t, op.target)
				if n := e.okCount(op.target); n != 0 {
					t.Errorf("%s ok entries = %d, want 0", op.target, n)
				}
				noBackendTextInEntries(t, e.entries(), op.target)
			}
		})
	}
	t.Run("cancelled caller", func(t *testing.T) {
		t.Parallel()
		cancelledViewCallsAreAudited(t, newEnv(t, s.nb))
	})
}

// cancelledViewCallsAreAudited checks that a caller whose context is already cancelled gets context.Canceled, not a
// denial, and that exactly one entry with a fixed outcome lands for the call: refused (reason error) for Read, Status
// and LeakCheck, which reach View, and denied (reason error) for RunResult, whose SuiteOfRun lookup fails. The audit
// append is detached from the caller (NFR-4).
func cancelledViewCallsAreAudited(t *testing.T, e *env) {
	t.Helper()
	rev := e.active()
	e.grant(rev, run1, asg1)
	ops := []struct {
		target  string
		outcome string
		other   string
		call    func(ctx context.Context) error
	}{
		{targetRead, outcomeDenied, outcomeRefused, func(ctx context.Context) error { _, err := e.store.Read(ctx, "qe", suite, rev); return err }},
		{targetStatus, outcomeDenied, outcomeRefused, func(ctx context.Context) error { _, err := e.store.Status(ctx, credScheduler, suite); return err }},
		{targetLeakCheck, outcomeDenied, outcomeRefused, func(ctx context.Context) error {
			_, err := e.store.LeakCheck(ctx, "qe", holdout.LeakRequest{
				Suite: suite, Revision: rev,
				Files: []holdout.PublicFile{{Path: publicFile, Bytes: []byte("package a")}},
			})
			return err
		}},
		{targetRunResultFull, outcomeDenied, outcomeRefused, func(ctx context.Context) error { _, err := e.store.RunResult(ctx, credScheduler, run1); return err }},
	}
	for _, op := range ops {
		cctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := op.call(cctx); !errors.Is(err, context.Canceled) || errors.Is(err, holdout.ErrDenied) {
			t.Errorf("%s err = %v, want context.Canceled and not ErrDenied", op.target, err)
		}
		// The audit append is detached from the cancelled caller, so exactly one entry lands, with the op's outcome.
		if got := reasonsOf(e.entries(), op.target, op.outcome); !slices.Equal(got, []string{reasonError}) {
			t.Errorf("%s %s reasons = %v, want [%s]", op.target, op.outcome, got, reasonError)
		}
		if got := reasonsOf(e.entries(), op.target, op.other); len(got) != 0 {
			t.Errorf("%s %s reasons = %v, want none", op.target, op.other, got)
		}
		if n := e.okCount(op.target); n != 0 {
			t.Errorf("%s ok entries = %d, want 0", op.target, n)
		}
	}
}

// noBackendTextInEntries checks that the backend's error text ("database down") is not in any entry for target,
// whatever its outcome (denied, refused or ok): it is untrusted detail and stays out of the audit log (SEC-1).
func noBackendTextInEntries(t *testing.T, entries []audit.Entry, target string) {
	t.Helper()
	for i := range entries {
		if entries[i].Target == target && strings.Contains(fmt.Sprintf("%+v", entries[i]), "database down") {
			t.Errorf("%s %s entry contains the backend error text: %+v", target, entries[i].Outcome, entries[i])
		}
	}
}
