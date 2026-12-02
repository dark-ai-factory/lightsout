// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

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
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

const marker = "MARKER-private-value"

func fixedState() holdout.State {
	at := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	author := holdout.Author{Principal: "qe-agent", Session: "s-qe"}
	return holdout.State{
		Head: holdout.Revision("sha256:" + strings.Repeat("1", 64)),
		Revisions: map[holdout.Revision]*holdout.RevisionRecord{
			holdout.Revision("sha256:" + strings.Repeat("1", 64)): {
				Revision: holdout.Revision("sha256:" + strings.Repeat("1", 64)),
				Bundle: holdout.Bundle{
					Suite: suite, IntentRevision: intentV1,
					Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Layer: "go", Entry: "case-a", Private: []string{"case-a2"}}},
				},
				Status: holdout.StatusActive, Author: author, ProposedAt: at,
				Review: &holdout.ReviewRecord{
					Reviewer: holdout.Author{Principal: "rev", Session: "s-rev"}, Verdict: holdout.VerdictApprove,
					IntentRevision: intentV1, Reason: marker, At: at,
				},
				Attestation: &holdout.Attestation{Reviewer: author, Disclosed: map[string]bool{"case-a2": true}, At: at},
			},
		},
		Runs: map[string]*holdout.RunState{"run-1": {
			Record: holdout.RunRecord{RunID: "run-1", Suite: suite, Assignment: "asg-1"},
			Attempts: []holdout.AttemptState{
				{Number: 1, Assignment: "asg-1", ExpiresAt: at, Opened: true, Session: "s-r1", ReportBy: at.Add(time.Hour)},
				{Number: 2, Assignment: "asg-2", ExpiresAt: at},
			},
		}},
		Disclosed: map[string]bool{"case-a2": true},
	}
}

func TestCheckAppendOnly(t *testing.T) { // NFR-4, INT-9
	t.Parallel()
	r1 := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	r2 := holdout.Revision("sha256:" + strings.Repeat("2", 64))
	newRev := func(st *holdout.State, mod func(*holdout.RevisionRecord)) {
		rec := &holdout.RevisionRecord{Revision: r2, Bundle: holdout.Bundle{Suite: suite, IntentRevision: intentV1}, Status: holdout.StatusProposed}
		mod(rec)
		st.Revisions[r2] = rec
	}
	cases := []struct {
		name     string
		mutate   func(*holdout.State)
		conflict bool
	}{
		{"unchanged", func(*holdout.State) {}, false},
		{"new proposed revision", func(st *holdout.State) { newRev(st, func(*holdout.RevisionRecord) {}) }, false},
		{"new run with a fresh attempt", func(st *holdout.State) {
			st.Runs["run-2"] = &holdout.RunState{Attempts: []holdout.AttemptState{{Number: 1, Assignment: "asg-9"}}}
		}, false},
		{"INT-6 new revision born active without a review", func(st *holdout.State) {
			newRev(st, func(r *holdout.RevisionRecord) { r.Status = holdout.StatusActive })
		}, true},
		{"INT-6 new revision born frozen", func(st *holdout.State) {
			newRev(st, func(r *holdout.RevisionRecord) { r.Status = holdout.StatusFrozen })
		}, true},
		{"INT-9 new revision born with a review", func(st *holdout.State) {
			newRev(st, func(r *holdout.RevisionRecord) {
				r.Review = &holdout.ReviewRecord{Verdict: holdout.VerdictApprove, IntentRevision: intentV1}
			})
		}, true},
		{"NFR-4 new run whose first attempt is opened with an outcome", func(st *holdout.State) {
			st.Runs["run-2"] = &holdout.RunState{Attempts: []holdout.AttemptState{
				{Number: 1, Assignment: "asg-9", Opened: true, Outcome: &holdout.Outcome{Passed: true}},
			}}
		}, true},
		{"NFR-4 abandoned attempt appended to an existing run", func(st *holdout.State) {
			st.Runs["run-1"].Attempts = append(st.Runs["run-1"].Attempts, holdout.AttemptState{Number: 3, Assignment: "asg-3", Abandoned: true})
		}, true},
		{"head and last reject are free", func(st *holdout.State) { st.Head, st.LastReject = "", []string{"SC-1"} }, false},
		{"same instant in another zone", func(st *holdout.State) {
			st.Revisions[r1].ProposedAt = st.Revisions[r1].ProposedAt.In(time.FixedZone("x", 3600))
		}, false},
		{"attestation replaced", func(st *holdout.State) {
			st.Revisions[r1].Attestation = &holdout.Attestation{Disclosed: map[string]bool{"case-a2": true, "z": true}}
		}, false},
		{"disclosure added", func(st *holdout.State) { st.Disclosed["z"] = true }, false},
		{"attempt appended", func(st *holdout.State) {
			st.Runs["run-1"].Attempts = append(st.Runs["run-1"].Attempts, holdout.AttemptState{Number: 3, Assignment: "asg-3"})
		}, false},
		{"unopened attempt opens, abandons and records", func(st *holdout.State) {
			a := &st.Runs["run-1"].Attempts[1]
			a.Opened, a.Session, a.Abandoned, a.Outcome = true, "s", true, &holdout.Outcome{Passed: true}
		}, false},
		{"revision removed", func(st *holdout.State) { delete(st.Revisions, r1) }, true},
		{"bundle changed", func(st *holdout.State) { st.Revisions[r1].Bundle.Scenarios[0].Private = []string{marker} }, true},
		{"author changed", func(st *holdout.State) { st.Revisions[r1].Author.Principal = marker }, true},
		{"review cleared", func(st *holdout.State) { st.Revisions[r1].Review = nil }, true},
		{"review changed", func(st *holdout.State) { st.Revisions[r1].Review.Reason = "other" }, true},
		{"attestation cleared", func(st *holdout.State) { st.Revisions[r1].Attestation = nil }, true},
		{"disclosure removed", func(st *holdout.State) { delete(st.Disclosed, "case-a2") }, true},
		{"run removed", func(st *holdout.State) { delete(st.Runs, "run-1") }, true},
		{"run record changed", func(st *holdout.State) { st.Runs["run-1"].Record.Assignment = marker }, true},
		{"attempt removed", func(st *holdout.State) { st.Runs["run-1"].Attempts = st.Runs["run-1"].Attempts[:1] }, true},
		{"attempt assignment changed", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Assignment = marker }, true},
		{"opened cleared", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Opened = false }, true},
		{"session changed", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Session = marker }, true},
		{"report by changed", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].ReportBy = time.Time{} }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, after := fixedState(), fixedState()
			c.mutate(&after)
			err := holdout.CheckAppendOnly(&before, &after)
			switch {
			case !c.conflict && err != nil:
				t.Fatalf("got %v", err)
			case c.conflict && !errors.Is(err, holdout.ErrConflict):
				t.Fatalf("got %v, want ErrConflict", err)
			case err != nil && strings.Contains(err.Error(), marker):
				t.Errorf("the error echoes a value: %v", err)
			}
		})
	}
}

func TestCheckAppendOnly_StatusTransitions(t *testing.T) { // INT-9, INT-6
	t.Parallel()
	r1 := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	const (
		approved = "approved" // the fixture's own approving review
		rejected = "rejected" // a rejecting review
		none     = "none"     // no review
	)
	cases := []struct {
		name     string
		from, to holdout.Status
		review   string
		conflict bool
	}{
		{"proposed to active with approval", holdout.StatusProposed, holdout.StatusActive, approved, false},
		{"proposed to rejected with a reject review", holdout.StatusProposed, holdout.StatusRejected, rejected, false},
		{"active to stale", holdout.StatusActive, holdout.StatusStale, approved, false},
		{"active to frozen", holdout.StatusActive, holdout.StatusFrozen, approved, false},
		{"active to superseded", holdout.StatusActive, holdout.StatusSuperseded, approved, false},
		{"stale to superseded", holdout.StatusStale, holdout.StatusSuperseded, approved, false},
		{"frozen to superseded", holdout.StatusFrozen, holdout.StatusSuperseded, approved, false},
		{"proposed to active without a review", holdout.StatusProposed, holdout.StatusActive, none, true},
		{"proposed to active with a reject review", holdout.StatusProposed, holdout.StatusActive, rejected, true},
		{"proposed to rejected without a review", holdout.StatusProposed, holdout.StatusRejected, none, true},
		{"proposed to rejected with an approve review", holdout.StatusProposed, holdout.StatusRejected, approved, true},
		{"proposed to stale", holdout.StatusProposed, holdout.StatusStale, approved, true},
		{"rejected to active", holdout.StatusRejected, holdout.StatusActive, approved, true},
		{"rejected to proposed", holdout.StatusRejected, holdout.StatusProposed, approved, true},
		{"rejected to superseded", holdout.StatusRejected, holdout.StatusSuperseded, approved, true},
		{"superseded to active", holdout.StatusSuperseded, holdout.StatusActive, approved, true},
		{"frozen to active", holdout.StatusFrozen, holdout.StatusActive, approved, true},
		{"stale to active", holdout.StatusStale, holdout.StatusActive, approved, true},
		{"stale to frozen", holdout.StatusStale, holdout.StatusFrozen, approved, true},
		{"active to proposed", holdout.StatusActive, holdout.StatusProposed, approved, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, after := fixedState(), fixedState()
			for _, st := range []*holdout.State{&before, &after} {
				rec := st.Revisions[r1]
				switch c.review {
				case none:
					rec.Review = nil
				case rejected:
					rec.Review.Verdict = holdout.VerdictReject
				}
				rec.Status = c.from
			}
			after.Revisions[r1].Status = c.to
			err := holdout.CheckAppendOnly(&before, &after)
			switch {
			case !c.conflict && err != nil:
				t.Fatalf("got %v", err)
			case c.conflict && !errors.Is(err, holdout.ErrConflict):
				t.Fatalf("got %v, want ErrConflict", err)
			}
		})
	}
}

func TestCheckStorable(t *testing.T) { // NFR-4
	t.Parallel()
	r1 := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	st := fixedState()
	if err := holdout.CheckStorable(suite, &st); err != nil {
		t.Fatalf("a valid state: %v", err)
	}
	cases := []struct {
		name   string
		suite  holdout.SuiteID
		mutate func(*holdout.State)
	}{
		{"bad suite", holdout.SuiteID{Repo: repo}, func(*holdout.State) {}},
		{"nul in the repo", holdout.SuiteID{Repo: repo + "\x00", Issue: 1}, func(*holdout.State) {}},
		{"nil revision", suite, func(st *holdout.State) { st.Revisions["x"] = nil }},
		{"key mismatch", suite, func(st *holdout.State) { st.Revisions["x"] = st.Revisions[r1] }},
		{"file bytes", suite, func(st *holdout.State) { st.Revisions[r1].Bundle.Files = []holdout.File{{Path: "a"}} }},
		{"status", suite, func(st *holdout.State) { st.Revisions[r1].Status = holdout.Status(marker) }},
		{"verdict", suite, func(st *holdout.State) { st.Revisions[r1].Review.Verdict = holdout.Verdict(marker) }},
		{"false disclosed", suite, func(st *holdout.State) { st.Disclosed[marker] = false }},
		{"attempt zero", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Number = 0 }},
		{"attempt repeat", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Number = 1 }},
		{"session unopened", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Session = "s" }},
		{"outcome unopened", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Outcome = &holdout.Outcome{} }},
		{"invalid utf-8", suite, func(st *holdout.State) { st.Revisions[r1].Review.Reason = marker + "\xff" }},
		{"nul", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Session = marker + "\x00" }},
		{"suite issue past int32", holdout.SuiteID{Repo: repo, Issue: math.MaxInt32 + 1}, func(*holdout.State) {}},
		{"run suite issue past int32", suite, func(st *holdout.State) {
			st.Runs["run-1"].Record.Suite.Issue = math.MaxInt32 + 1
		}},
		{"attempt number past int32", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Number = math.MaxInt32 + 1 }},
		{"run suite issue zero", suite, func(st *holdout.State) { st.Runs["run-1"].Record.Suite.Issue = 0 }},
		{"run suite issue below int32", suite, func(st *holdout.State) {
			st.Runs["run-1"].Record.Suite.Issue = math.MinInt32 - 1
		}},
		{"year 10000", suite, func(st *holdout.State) { st.Revisions[r1].ProposedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }},
		{"nanoseconds", suite, func(st *holdout.State) { st.Revisions[r1].Review.At = time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st := fixedState()
			c.mutate(&st)
			err := holdout.CheckStorable(c.suite, &st)
			if !errors.Is(err, holdout.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
			if strings.Contains(err.Error(), marker) {
				t.Errorf("the error echoes a value: %v", err)
			}
		})
	}
	for _, f := range [][]holdout.File{
		{{Path: "a\x00"}}, {{Path: "\xff"}}, {{Path: "a", Kind: "k\x00"}}, {{Path: "a", Kind: "\xff"}},
	} {
		if err := holdout.CheckStorableFiles(f); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("CheckStorableFiles(%+v): %v", f, err)
		}
	}
	big := make([]byte, holdout.MaxFileBytes+1)
	many := make([]holdout.File, holdout.MaxBundleBytes/holdout.MaxFileBytes+1)
	for i := range many {
		many[i] = holdout.File{Path: "a", Kind: holdout.KindTest, Bytes: big[:holdout.MaxFileBytes]}
	}
	for name, f := range map[string][]holdout.File{
		"file over MaxFileBytes":  {{Path: "a", Kind: holdout.KindTest, Bytes: big}},
		"sum over MaxBundleBytes": many,
		"path over MaxPathBytes":  {{Path: strings.Repeat("p", holdout.MaxPathBytes+1), Kind: holdout.KindTest}},
		"bogus kind":              {{Path: "a", Kind: "bogus"}},
		"empty kind":              {{Path: "a"}},
	} {
		err := holdout.CheckStorableFiles(f)
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
	for name, f := range map[string][]holdout.File{
		"file of exactly MaxFileBytes":  {{Path: "a", Kind: holdout.KindFixture, Bytes: big[:holdout.MaxFileBytes]}},
		"path of exactly MaxPathBytes":  {{Path: strings.Repeat("p", holdout.MaxPathBytes), Kind: holdout.KindAssertion}},
		"sum of exactly MaxBundleBytes": many[:holdout.MaxBundleBytes/holdout.MaxFileBytes],
	} {
		if err := holdout.CheckStorableFiles(f); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bin := []holdout.File{{Path: "a", Kind: holdout.KindTest, Bytes: []byte{0, 0xff}}}
	if err := holdout.CheckStorableFiles(bin); err != nil {
		t.Errorf("binary bytes: %v", err)
	}
}

type durableWrap struct{ holdout.Backend }

func (durableWrap) Durable() {}

func TestNew_WholeMicroseconds(t *testing.T) { // NFR-4
	t.Parallel()
	cfg := func(ttl, maxRun time.Duration) holdout.Config {
		return holdout.Config{
			Halt: running{}, Backend: memholdout.New(), Verifier: fakeVerifier{m: workloads}, Intents: &fakeIntents{}, Audit: &recordingAudit{},
			Clock: time.Now, GrantTTL: ttl, MaxRunDuration: maxRun,
		}
	}
	if _, err := holdout.New(cfg(time.Minute, time.Minute)); err != nil {
		t.Errorf("whole microseconds refused: %v", err)
	}
	if _, err := holdout.New(cfg(time.Minute/7, time.Minute)); err == nil {
		t.Error("a sub-microsecond grant ttl was accepted")
	}
	if _, err := holdout.New(cfg(time.Minute, time.Minute/7)); err == nil {
		t.Error("a sub-microsecond max run duration was accepted")
	}
}

func TestNew_RequireDurable(t *testing.T) { // INT-6, NFR-4
	t.Parallel()
	cfg := func(b holdout.Backend, require bool) holdout.Config {
		return holdout.Config{
			Halt: running{}, Backend: b, Verifier: fakeVerifier{m: workloads}, Intents: &fakeIntents{}, Audit: &recordingAudit{},
			Clock: time.Now, MaxRunDuration: time.Minute, RequireDurable: require,
		}
	}
	if _, err := holdout.New(cfg(memholdout.New(), true)); !errors.Is(err, holdout.ErrNotDurable) {
		t.Errorf("memory backend with RequireDurable: %v, want ErrNotDurable", err)
	}
	if _, err := holdout.New(cfg(durableWrap{memholdout.New()}, true)); err != nil {
		t.Errorf("durable backend with RequireDurable: %v", err)
	}
	if _, err := holdout.New(cfg(memholdout.New(), false)); err != nil {
		t.Errorf("memory backend without RequireDurable: %v", err)
	}
}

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

func TestRun_AuditFlushedOnlyOnCommit(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t)
	rec := &recordingAudit{}
	tb := &txAuditBackend{Backend: memholdout.New()}
	st, err := holdout.New(holdout.Config{
		Halt: running{}, Backend: tb, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Audit: rec,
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
	if _, err = st.Review(ctx, "reviewer", holdout.ReviewRequest{Suite: suite, Revision: first, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); err != nil {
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
	if _, err = st.IssueGrant(ctx, "scheduler", runRecord(first, "run-1", "asg-1")); !errors.Is(err, errCommit) {
		t.Fatalf("IssueGrant with a failing commit: %v", err)
	}
	if _, err = st.Propose(ctx, "qe", e.successor(first, "next")); !errors.Is(err, errCommit) {
		t.Fatalf("Propose with a failing commit: %v", err)
	}
	if tb.committedCount("holdout.issue-grant") != 0 || tb.committedCount("holdout.propose") != 1 || rec.count("holdout.issue-grant", "ok") != 0 {
		t.Error("a failed commit left a success entry")
	}
	tb.setFail(false)
	if _, err = st.IssueGrant(ctx, "scheduler", runRecord(first, "run-1", "asg-1")); err != nil {
		t.Fatal(err)
	}
	if tb.committedCount("holdout.issue-grant") != 1 {
		t.Errorf("issue-grant entries = %d, want 1", tb.committedCount("holdout.issue-grant"))
	}
}

func TestRun_CommitConflictIsAudited(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t)
	rec := &recordingAudit{}
	tb := &txAuditBackend{Backend: memholdout.New()}
	st, err := holdout.New(holdout.Config{
		Halt: running{}, Backend: tb, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Audit: rec,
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
	if _, err = st.Review(ctx, "reviewer", holdout.ReviewRequest{Suite: suite, Revision: first, IntentRevision: intentV1, Verdict: holdout.VerdictApprove}); err != nil {
		t.Fatal(err)
	}
	tb.mu.Lock()
	tb.failCommit, tb.failWith = true, fmt.Errorf("run is taken: %w", holdout.ErrConflict)
	tb.mu.Unlock()
	if _, err = st.IssueGrant(ctx, "scheduler", runRecord(first, "run-1", "asg-1")); !errors.Is(err, holdout.ErrConflict) {
		t.Fatalf("IssueGrant: %v, want ErrConflict", err)
	}
	if tb.committedCount("holdout.issue-grant") != 0 {
		t.Error("a conflicting commit left a success entry")
	}
	if n := rec.count("holdout.issue-grant", "refused"); n != 1 {
		t.Errorf("refused entries = %d, want 1", n)
	}
}

func TestRun_AuditFlushWithoutTxAuditor(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t)
	rec := &recordingAudit{}
	s2, err := holdout.New(holdout.Config{
		Halt: running{}, Backend: memholdout.New(), Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Audit: rec,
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

func TestApprove_AbandonedEntryFlushedAfterIntentLookup(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t)
	a := e.active()
	e.grant(a, "run-1", "asg-1")
	if _, err := e.store.Open(e.ctx(), "runner-a", "run-1", 1); err != nil {
		t.Fatal(err)
	}
	next := e.propose(e.successor(a, "next"))
	*e.now = e.now.Add(30 * time.Minute) // the attempt is past its report deadline
	log := &orderLog{}
	st, err := holdout.New(holdout.Config{
		Halt: running{}, Backend: e.backend, Verifier: fakeVerifier{m: workloads}, Intents: orderIntents{e.intents, log}, Audit: orderAudit{log},
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Review(e.ctx(), "reviewer", holdout.ReviewRequest{Suite: suite, Revision: next, IntentRevision: intentV1, Verdict: holdout.VerdictApprove})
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

func TestUpdateFailureIsAudited(t *testing.T) { // NFR-4
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		reason string
	}{
		{"invalid", fmt.Errorf("bad: %w", holdout.ErrInvalid), "invalid"},
		{"plain error", errors.New("database down"), "error"},
		{"retry", fmt.Errorf("busy: %w", store.ErrRetry), "retry"},
		{"audit", fmt.Errorf("append: %w", holdout.ErrAudit), "audit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			st := e.storeOn(failUpdateBackend{Backend: e.backend, err: c.err})
			if _, err := st.Propose(e.ctx(), "qe", bundle("", intentV1)); !errors.Is(err, c.err) {
				t.Fatalf("Propose: got %v, want %v", err, c.err)
			}
			if got := reasonsOf(e.entries(), "holdout.propose", "refused"); !slices.Equal(got, []string{c.reason}) {
				t.Errorf("refused reasons = %v, want [%s]", got, c.reason)
			}
		})
	}
}

func TestRunnerUpdateFailureIsAudited(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t)
	e.grant(e.active(), "run-1", "asg-1")
	st := e.storeOn(failUpdateBackend{Backend: e.backend, err: fmt.Errorf("busy: %w", store.ErrRetry)})
	if _, err := st.Open(e.ctx(), "runner-a", "run-1", 1); !errors.Is(err, store.ErrRetry) {
		t.Fatalf("Open: %v", err)
	}
	if got := reasonsOf(e.entries(), "holdout.open", "denied"); !slices.Equal(got, []string{"retry"}) {
		t.Errorf("denied reasons = %v, want [retry]", got)
	}
}

func TestStatusSuiteIssueRange(t *testing.T) { // NFR-4, INT-6
	t.Parallel()
	e := newEnv(t)
	before := e.backend.calls.Load()
	huge := holdout.SuiteID{Repo: repo, Issue: math.MaxInt32 + 1}
	if _, err := e.store.Status(e.ctx(), "scheduler", huge); !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("Status: got %v, want ErrInvalid", err)
	}
	if n := e.backend.calls.Load() - before; n != 0 {
		t.Errorf("backend calls = %d, want 0", n)
	}
	var n int
	for _, en := range e.entries() {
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

func TestAuditSurvivesCancelledCaller(t *testing.T) { // NFR-4
	t.Parallel()
	e := newEnv(t)
	la := &liveCtxAudit{inner: e.audit}
	st, err := holdout.New(holdout.Config{
		Halt: running{}, Backend: e.backend, Verifier: fakeVerifier{m: workloads}, Intents: e.intents, Audit: la,
		Clock: func() time.Time { return *e.now }, GrantTTL: time.Hour, MaxRunDuration: 30 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(t.Context())
	cancel()

	read := func() []audit.Entry {
		en, err := e.mem.Read(t.Context(), 1, audit.MaxReadLimit)
		if err != nil {
			t.Fatal(err)
		}
		return en
	}

	// A refused write.
	if _, err := st.Propose(cctx, "qe", bundle("", intentV1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Propose err = %v, want context.Canceled", err)
	}
	got := 0
	for _, en := range read() {
		if en.Target == "holdout.propose" {
			got++
		}
	}
	if got != 1 || la.saw != 1 {
		t.Fatalf("propose entries = %d, live appends = %d; want 1 and 1", got, la.saw)
	}

	// A denied read.
	before := len(read())
	if _, err := st.Read(cctx, "coder", suite, ""); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("Read err = %v, want ErrDenied", err)
	}
	en := read()
	if len(en) != before+1 || en[len(en)-1].Target != "holdout.read" {
		t.Fatalf("entries %d -> %d, last %+v; want one new holdout.read denial", before, len(en), en[len(en)-1])
	}
}
