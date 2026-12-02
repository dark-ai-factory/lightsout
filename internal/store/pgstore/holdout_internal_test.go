// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestHoldoutErrContextKeepsOnlySentinel(t *testing.T) { // AGT-2, INT-6
	t.Parallel()
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded} {
		pe := &pgconn.PgError{Code: "57014", Message: "secret"}
		err := holdoutErr("holdout write", fmt.Errorf("x: %w", errors.Join(sentinel, pe)))
		if !errors.Is(err, sentinel) {
			t.Errorf("%v lost: %v", sentinel, err)
		}
		var got *pgconn.PgError
		if errors.As(err, &got) {
			t.Errorf("%v: the PgError is reachable", sentinel)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%v: the error carries driver text: %v", sentinel, err)
		}
	}
}

func TestHoldoutErrNoPrivateBytes(t *testing.T) { // AGT-2, INT-6
	t.Parallel()
	const marker = "PRIVATE-MARKER-7f3a"
	cases := []struct {
		code string
		want error
	}{
		{"23505", holdout.ErrConflict},
		{"23001", holdout.ErrConflict}, // INT-6, NFR-4: a trigger refusal is ErrConflict
		{"23514", holdout.ErrInvalid},
		{"22021", holdout.ErrInvalid},
		{"55P03", store.ErrRetry},
		{"XX000", nil},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			t.Parallel()
			pe := &pgconn.PgError{Code: c.code, Message: marker, Detail: "Key (x)=(" + marker + ") " + marker, Where: marker, ConstraintName: "holdout_runs_pkey"}
			err := holdoutErr("holdout write", fmt.Errorf("exec: %w", pe))
			if err == nil {
				t.Fatal("nil error")
			}
			if strings.Contains(err.Error(), marker) {
				t.Errorf("the error carries private bytes: %v", err)
			}
			var got *pgconn.PgError
			if errors.As(err, &got) {
				t.Error("the PgError is reachable from the result")
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("got %v, want %v", err, c.want)
			}
			if !strings.Contains(err.Error(), "holdout write") {
				t.Errorf("the operation is not named: %v", err)
			}
		})
	}
	// Sentinels and context errors pass through unchanged.
	for _, e := range []error{holdout.ErrConflict, holdout.ErrInvalid, store.ErrRetry} {
		if got := holdoutErr("op", e); !errors.Is(got, e) {
			t.Errorf("sentinel %v lost: %v", e, got)
		}
	}
	// An error that is not a PgError may carry anything the driver echoes: no text is forwarded.
	if got := holdoutErr("op", errors.New(marker)); strings.Contains(got.Error(), marker) {
		t.Errorf("a driver error was forwarded: %v", got)
	}
}

func TestHoldoutWriteVerify(t *testing.T) { // NFR-4
	t.Parallel()
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	mk := func() holdout.State {
		return holdout.State{
			Head: rev, LastReject: []string{"SC-1"}, Disclosed: map[string]bool{"c": true},
			Revisions: map[holdout.Revision]*holdout.RevisionRecord{rev: {
				Revision: rev, Status: holdout.StatusActive, ProposedAt: at,
				Bundle: holdout.Bundle{Suite: holdout.SuiteID{Repo: "r", Issue: 1}, Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Entry: "e"}}},
				Review: &holdout.ReviewRecord{Verdict: holdout.VerdictApprove, At: at},
			}},
			Runs: map[string]*holdout.RunState{"run": {Attempts: []holdout.AttemptState{{Number: 1, Assignment: "a", Opened: true, ReportBy: at}}}},
		}
	}
	want, got := mk(), mk()
	got.Revisions[rev].Bundle.Files = []holdout.File{} // empty and nil are the same
	if err := holdoutVerify(&want, &got); err != nil {
		t.Fatalf("equal states: %v", err)
	}
	now := time.Now()
	for name, mut := range map[string]func(*holdout.State){
		"last reject nil vs empty":     func(s *holdout.State) { s.LastReject = []string{} },
		"disclosed empty":              func(s *holdout.State) { s.Disclosed = map[string]bool{} },
		"review mismatched empty":      func(s *holdout.State) { s.Revisions[rev].Review.Mismatched = []string{} },
		"proposed at local, monotonic": func(s *holdout.State) { s.Revisions[rev].ProposedAt = now },
	} {
		w, g := mk(), mk()
		switch name {
		case "proposed at local, monotonic":
			w.Revisions[rev].ProposedAt = now.UTC()
		case "last reject nil vs empty":
			w.LastReject = nil
		case "disclosed empty":
			w.Disclosed = nil
		}
		mut(&g)
		if err := holdoutVerify(&w, &g); err != nil {
			t.Errorf("%s: equal states refused: %v", name, err)
		}
	}
	{
		w, g := mk(), mk()
		w.Runs["run"].Attempts, g.Runs["run"].Attempts = nil, []holdout.AttemptState{}
		w.Runs["idle"], g.Runs["idle"] = &holdout.RunState{}, &holdout.RunState{Attempts: []holdout.AttemptState{}}
		if err := holdoutVerify(&w, &g); err != nil {
			t.Errorf("attempts nil vs empty: %v", err)
		}
	}
	for name, mut := range map[string]func(*holdout.State){
		"head":         func(s *holdout.State) { s.Head = "x" },
		"last reject":  func(s *holdout.State) { s.LastReject = []string{"SC-2"} },
		"disclosed":    func(s *holdout.State) { s.Disclosed["d"] = true },
		"status":       func(s *holdout.State) { s.Revisions[rev].Status = holdout.StatusStale },
		"proposed at":  func(s *holdout.State) { s.Revisions[rev].ProposedAt = at.Add(time.Microsecond) },
		"bundle":       func(s *holdout.State) { s.Revisions[rev].Bundle.Scenarios[0].Entry = "PRIVATE" },
		"review":       func(s *holdout.State) { s.Revisions[rev].Review.Reason = "PRIVATE" },
		"attestation":  func(s *holdout.State) { s.Revisions[rev].Attestation = &holdout.Attestation{} },
		"run":          func(s *holdout.State) { s.Runs["run"].Record.Assignment = "PRIVATE" },
		"attempt":      func(s *holdout.State) { s.Runs["run"].Attempts[0].Session = "PRIVATE" },
		"report by":    func(s *holdout.State) { s.Runs["run"].Attempts[0].ReportBy = time.Time{} },
		"outcome":      func(s *holdout.State) { s.Runs["run"].Attempts[0].Outcome = &holdout.Outcome{Passed: true} },
		"revision set": func(s *holdout.State) { delete(s.Revisions, rev) },
		"private":      func(s *holdout.State) { s.Revisions[rev].Bundle.Scenarios[0].Private = []string{"PRIVATE"} },
		"attested": func(s *holdout.State) {
			s.Revisions[rev].Attestation = &holdout.Attestation{Disclosed: map[string]bool{"PRIVATE": true}}
		},
	} {
		g := mk()
		mut(&g)
		err := holdoutVerify(&want, &g)
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: a one-field difference was accepted: %v", name, err)
		} else if strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: the error names a value: %v", name, err)
		}
	}
}

func TestHoldoutEncodingRefusesWhatDoesNotRoundTrip(t *testing.T) { // NFR-4
	t.Parallel()
	b := holdout.Bundle{
		Suite: holdout.SuiteID{Repo: "r", Issue: 1}, IntentRevision: "i",
		Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Layer: "go", Entry: "e"}},
	}
	if _, err := encodeBundle(b); err != nil {
		t.Fatalf("a valid bundle: %v", err)
	}
	b.Correction = &holdout.Correction{Replaces: "r", FailedRun: "x", Reason: "bad \xff reason"}
	if _, err := encodeBundle(b); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("invalid UTF-8 in a correction reason: %v", err)
	}
	if _, err := encodeFiles([]holdout.FileMeta{{Path: "a\xff"}}); !errors.Is(err, holdout.ErrInvalid) {
		t.Errorf("invalid UTF-8 in a file path: %v", err)
	}
	if _, err := decodeBundle([]byte(`{"v":2}`)); err == nil {
		t.Error("an unknown version was accepted")
	}
	if _, err := decodeBundle([]byte(`{"v":1,"extra":true}`)); err == nil {
		t.Error("an unknown field was accepted")
	}
}

// fakeTimers hands out timers the test fires by hand.
type fakeTimers struct {
	mu sync.Mutex
	ch []chan time.Time
	// changed is closed and replaced each time a timer is handed out, so waiters wake on the event without polling.
	changed chan struct{}
}

func (f *fakeTimers) after(time.Duration) (<-chan time.Time, func() bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed == nil {
		f.changed = make(chan struct{})
	}
	c := make(chan time.Time, 1)
	f.ch = append(f.ch, c)
	close(f.changed)
	f.changed = make(chan struct{})
	return c, func() bool { return true }
}

func (f *fakeTimers) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ch)
}

// gateFailsafe bounds every wait in the gate tests so a regression fails the subtest instead of hanging.
const gateFailsafe = time.Minute

// waitTimers blocks until n timers have been handed out. It waits for the event; the one-minute deadline is only a
// failsafe so a broken test fails instead of hanging.
func (f *fakeTimers) waitTimers(t *testing.T, n int) {
	t.Helper()
	failsafe := time.NewTimer(gateFailsafe)
	defer failsafe.Stop()
	for {
		f.mu.Lock()
		if f.changed == nil {
			f.changed = make(chan struct{})
		}
		got, c := len(f.ch), f.changed
		f.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-c:
		case <-failsafe.C:
			t.Fatalf("%d timers handed out, want %d", f.count(), n)
		}
	}
}

func (f *fakeTimers) fire(i int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ch[i] <- time.Time{}
}

func gateRefs(g *suiteGates) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.m)
}

func TestSuiteGate(t *testing.T) { // INT-6
	t.Parallel()
	a := holdout.SuiteID{Repo: "github:1", Issue: 1}
	b := holdout.SuiteID{Repo: "github:1", Issue: 2}
	type result struct {
		rel func()
		err error
	}
	// start acquires on a goroutine and returns its result channel once the waiter holds a timer. It takes the
	// calling subtest's t so a failure ends that subtest's goroutine.
	start := func(t *testing.T, g *suiteGates, ft *fakeTimers, ctx context.Context, s holdout.SuiteID, wantTimers int) <-chan result {
		t.Helper()
		out := make(chan result, 1)
		go func() {
			rel, err := g.acquire(ctx, s, time.Hour)
			out <- result{rel, err}
		}()
		ft.waitTimers(t, wantTimers)
		return out
	}
	// recv reads a waiter's result, failing the calling subtest if it does not arrive within gateFailsafe.
	recv := func(t *testing.T, w <-chan result) result {
		t.Helper()
		failsafe := time.NewTimer(gateFailsafe)
		defer failsafe.Stop()
		select {
		case r := <-w:
			return r
		case <-failsafe.C:
			t.Fatalf("waiter did not return within %v", gateFailsafe)
			return result{}
		}
	}

	t.Run("timeout is ErrRetry and cleans up", func(t *testing.T) {
		t.Parallel()
		ft := &fakeTimers{}
		g := &suiteGates{after: ft.after}
		rel, err := g.acquire(t.Context(), a, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		w := start(t, g, ft, t.Context(), a, 2)
		ft.fire(1)
		if r := recv(t, w); !errors.Is(r.err, store.ErrRetry) {
			t.Fatalf("waiter err = %v, want ErrRetry", r.err)
		}
		if n := gateRefs(g); n != 1 {
			t.Fatalf("entries after timeout = %d, want 1 (holder)", n)
		}
		rel()
		if n := gateRefs(g); n != 0 {
			t.Fatalf("entries after release = %d, want 0", n)
		}
	})
	t.Run("cancelled ctx", func(t *testing.T) {
		t.Parallel()
		ft := &fakeTimers{}
		g := &suiteGates{after: ft.after}
		rel, err := g.acquire(t.Context(), a, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		w := start(t, g, ft, ctx, a, 2)
		cancel()
		if r := recv(t, w); !errors.Is(r.err, context.Canceled) {
			t.Fatalf("waiter err = %v, want context.Canceled", r.err)
		}
		rel()
		if n := gateRefs(g); n != 0 {
			t.Fatalf("entries = %d, want 0", n)
		}
	})
	t.Run("other suite is not blocked", func(t *testing.T) {
		t.Parallel()
		ft := &fakeTimers{}
		g := &suiteGates{after: ft.after}
		rel, err := g.acquire(t.Context(), a, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		relB, err := g.acquire(t.Context(), b, time.Hour)
		if err != nil {
			t.Fatalf("other suite: %v", err)
		}
		relB()
		rel()
		if n := gateRefs(g); n != 0 {
			t.Fatalf("entries = %d, want 0", n)
		}
	})
	t.Run("release admits a queued waiter", func(t *testing.T) {
		t.Parallel()
		ft := &fakeTimers{}
		g := &suiteGates{after: ft.after}
		rel, err := g.acquire(t.Context(), a, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		w := start(t, g, ft, t.Context(), a, 2)
		rel()
		r := recv(t, w)
		if r.err != nil {
			t.Fatalf("waiter err = %v", r.err)
		}
		r.rel()
		if n := gateRefs(g); n != 0 {
			t.Fatalf("entries = %d, want 0", n)
		}
	})
}

func TestHoldoutProductionCodeAvoidsGoCmp(t *testing.T) { // NFR-4 (#84 gocmp-in-production)
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		for _, imp := range f.Imports {
			if strings.HasPrefix(strings.Trim(imp.Path.Value, `"`), "github.com/google/go-cmp") {
				t.Errorf("%s imports %s; go-cmp is test-only", name, imp.Path.Value)
			}
		}
	}
}

// noExecTx is a pgx.Tx that fails the test on any statement: the no-write path must run none.
type noExecTx struct {
	pgx.Tx
	t *testing.T
}

func (n noExecTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	n.t.Helper()
	n.t.Fatal("a statement ran on the no-write path")
	return pgconn.CommandTag{}, nil
}

func (n noExecTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	n.t.Helper()
	n.t.Fatal("a query ran on the no-write path")
	return nil, errors.New("unreachable")
}

func TestStoreHoldoutStateNoWriteStillVerifies(t *testing.T) { // NFR-4, INT-6 (fidelity of the no-write path)
	t.Parallel()
	suite := holdout.SuiteID{Repo: "r", Issue: 1}
	rev := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	mk := func(session string) holdout.State {
		return holdout.State{
			Head: rev,
			Revisions: map[holdout.Revision]*holdout.RevisionRecord{rev: {
				Revision: rev, Status: holdout.StatusActive, ProposedAt: at,
				Bundle: holdout.Bundle{Suite: suite},
			}},
			Runs: map[string]*holdout.RunState{"run": {
				Record:   holdout.RunRecord{RunID: "run", Suite: suite},
				Attempts: []holdout.AttemptState{{Number: 1, Assignment: "a", Session: session}},
			}},
		}
	}
	t.Run("a state storage would not reproduce is refused", func(t *testing.T) {
		t.Parallel()
		// Storage cannot hold a session on an unopened attempt, so this before simulates storage dropping a field.
		before := mk("x")
		st := before.Clone()
		st.Runs["run"].Attempts[0].Session = ""
		wrote, err := storeHoldoutState(t.Context(), noExecTx{t: t}, suite, &before, &st)
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Fatalf("got %v, want ErrInvalid", err)
		}
		if wrote {
			t.Error("wrote = true, want false")
		}
	})
	t.Run("an unchanged state passes", func(t *testing.T) {
		t.Parallel()
		before := mk("")
		st := before.Clone()
		wrote, err := storeHoldoutState(t.Context(), noExecTx{t: t}, suite, &before, &st)
		if err != nil {
			t.Fatalf("got %v, want nil", err)
		}
		if wrote {
			t.Error("wrote = true, want false")
		}
	})
}

func TestHoldoutWriteTxAppendStagesACopy(t *testing.T) { // NFR-4
	t.Parallel()
	tests := map[string]struct {
		rec    audit.Record
		mutate func(r *audit.Record)
	}{
		"decision": {
			rec: audit.Record{
				Actor:    audit.Actor{Kind: audit.ActorHuman, ID: "github:9"},
				Subject:  audit.Subject{Kind: audit.SubjectChange, Repo: "github:1", ID: "3"},
				Action:   audit.ActionDecision,
				Decision: &audit.Decision{Operation: "approve-scenarios", Role: "owner", Revision: strings.Repeat("a", 40), Verdict: audit.VerdictGranted},
				Attrs:    map[string]string{"k": "v"},
			},
			mutate: func(r *audit.Record) { r.Decision.Role = "changed" },
		},
		"link": {
			rec: audit.Record{
				Actor:           audit.Actor{Kind: audit.ActorFactory, ID: "wl-factory"},
				TemplateVersion: "factory@1",
				Subject:         audit.Subject{Kind: audit.SubjectChange, Repo: "github:1", ID: "3"},
				Action:          audit.ActionLink,
				Link:            &audit.Subject{Kind: audit.SubjectIssue, Repo: "github:1", ID: "1"},
				Attrs:           map[string]string{"k": "v"},
			},
			mutate: func(r *audit.Record) { r.Link.ID = "changed" },
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := &holdoutWriteTx{holdoutReadTx: &holdoutReadTx{}}
			r := tc.rec
			want := r.Clone()
			e, err := w.Append(t.Context(), r)
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			if diff := cmp.Diff(audit.Entry{}, e); diff != "" {
				t.Errorf("Append returned a non-zero entry (-want +got):\n%s", diff)
			}
			r.Attrs["k"] = "changed"
			tc.mutate(&r)
			if len(w.staged) != 1 {
				t.Fatalf("staged = %d records, want 1", len(w.staged))
			}
			if diff := cmp.Diff(want, w.staged[0]); diff != "" {
				t.Errorf("the staged record shares memory with the caller's (-want +got):\n%s", diff)
			}
		})
	}
}

func newWriteTx(t *testing.T) *holdoutWriteTx {
	t.Helper()
	return &holdoutWriteTx{holdoutReadTx: &holdoutReadTx{ctx: t.Context()}}
}

func validRecord() audit.Record {
	return audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorAgent, ID: "agent-1"},
		TemplateVersion: "tpl@1",
		Subject:         audit.Subject{Kind: audit.SubjectIssue, Repo: "github:1", ID: "7"},
		Action:          audit.ActionToolCall,
		Target:          "holdout.propose",
		Outcome:         "ok",
		Attrs:           map[string]string{"role": "qe"},
	}
}

func TestHoldoutWriteTxAppendValidates(t *testing.T) { // NFR-4
	t.Parallel()
	newTx, valid := newWriteTx, validRecord

	t.Run("invalid record is refused and poisons the write", func(t *testing.T) {
		t.Parallel()
		w := newTx(t)
		entry, err := w.Append(t.Context(), audit.Record{})
		if !errors.Is(err, audit.ErrInvalidRecord) || !errors.Is(err, holdout.ErrAudit) {
			t.Fatalf("Append(zero) = %v, want both ErrInvalidRecord and ErrAudit", err)
		}
		if entry.Seq != 0 || entry.Hash != (audit.Hash{}) {
			t.Errorf("entry = %+v, want zero", entry)
		}
		if len(w.staged) != 0 {
			t.Errorf("staged %d records, want 0", len(w.staged))
		}
		if w.sticky == nil {
			t.Fatal("sticky error not set")
		}
		if _, err = w.Append(t.Context(), valid()); err == nil || !errors.Is(err, holdout.ErrAudit) {
			t.Errorf("later valid Append = %v, want the sticky ErrAudit", err)
		}
	})

	t.Run("valid record is staged as a copy", func(t *testing.T) {
		t.Parallel()
		w := newTx(t)
		r := valid()
		entry, err := w.Append(t.Context(), r)
		if err != nil {
			t.Fatalf("Append = %v", err)
		}
		if entry.Seq != 0 || entry.Hash != (audit.Hash{}) {
			t.Errorf("entry = %+v, want zero", entry)
		}
		if len(w.staged) != 1 {
			t.Fatalf("staged %d records, want 1", len(w.staged))
		}
		r.Attrs["role"] = "mutated"
		if got := w.staged[0].Attrs["role"]; got != "qe" {
			t.Errorf("staged attr = %q, want the caller's mutation not to show", got)
		}
		if w.sticky != nil {
			t.Errorf("sticky = %v, want nil", w.sticky)
		}
	})
}

func TestHoldoutStickyResult(t *testing.T) { // NFR-4
	t.Parallel()
	plain := errors.New("holdout files: database error")
	recErr := fmt.Errorf("%w: %w", holdout.ErrAudit, audit.ValidateRecord(audit.Record{}))
	marker := errors.New("fn marker")
	tests := []struct {
		name        string
		ferr        error
		sticky      error
		want        error // the result must be this error (errors.Is)
		wantFn      error // when non-nil, the result must also wrap this error, which only the function error carries
		wantAudit   bool
		wantHalted  bool
		wantInvalid bool
	}{
		{name: "plain read error re-wrapped as audit", ferr: fmt.Errorf("%w: %w", holdout.ErrAudit, plain), sticky: plain, want: plain},
		{name: "halted wrapper is kept", ferr: fmt.Errorf("%w: %w: %w", marker, holdout.ErrHalted, plain), sticky: plain, want: plain, wantFn: marker, wantHalted: true},
		{name: "halted and audit wrapper keeps halted", ferr: fmt.Errorf("%w: %w: %w", holdout.ErrHalted, holdout.ErrAudit, plain), sticky: plain, want: plain, wantHalted: true, wantAudit: true},
		{name: "audit sticky re-wrapped as audit", ferr: fmt.Errorf("%w: %w: %w", marker, holdout.ErrAudit, recErr), sticky: recErr, want: recErr, wantFn: marker, wantAudit: true, wantInvalid: true},
		{name: "nil function error", ferr: nil, sticky: plain, want: plain},
		{name: "unrelated function error", ferr: errors.New("other"), sticky: plain, want: plain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := stickyResult(tt.ferr, tt.sticky)
			if !errors.Is(got, tt.want) {
				t.Fatalf("result = %v, want it to wrap %v", got, tt.want)
			}
			if tt.wantFn != nil && !errors.Is(got, tt.wantFn) {
				t.Errorf("result = %v, want the function error %v to come back", got, tt.wantFn)
			}
			if errors.Is(got, holdout.ErrAudit) != tt.wantAudit {
				t.Errorf("errors.Is(result, ErrAudit) = %v, want %v", !tt.wantAudit, tt.wantAudit)
			}
			if errors.Is(got, holdout.ErrHalted) != tt.wantHalted {
				t.Errorf("errors.Is(result, ErrHalted) = %v, want %v", !tt.wantHalted, tt.wantHalted)
			}
			if errors.Is(got, audit.ErrInvalidRecord) != tt.wantInvalid {
				t.Errorf("errors.Is(result, ErrInvalidRecord) = %v, want %v", !tt.wantInvalid, tt.wantInvalid)
			}
		})
	}
}

func TestHoldoutWriteTxAppendAfterReadFailure(t *testing.T) { // NFR-4
	t.Parallel()
	w := newWriteTx(t)
	w.fail("holdout files", errors.New("boom"))
	entry, err := w.Append(t.Context(), validRecord())
	if !errors.Is(err, w.sticky) {
		t.Fatalf("Append after a read failure = %v, want the sticky error", err)
	}
	if len(w.staged) != 0 {
		t.Errorf("staged %d records, want 0", len(w.staged))
	}
	if entry.Seq != 0 || entry.Hash != (audit.Hash{}) {
		t.Errorf("entry = %+v, want zero", entry)
	}
}
