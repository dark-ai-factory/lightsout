// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// acceptanceReader is a fake loop.AcceptanceRereader. It answers errs in order, then succeeds.
type acceptanceReader struct {
	mu    sync.Mutex
	nums  []int
	errs  []error
	acted int
}

func (f *acceptanceReader) RereadAcceptance(_ context.Context, _ forge.RepoID, number int) (func(context.Context, store.Txn) error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nums = append(f.nums, number)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return nil, err
	}
	return func(context.Context, store.Txn) error {
		f.mu.Lock()
		f.acted++
		f.mu.Unlock()
		return nil
	}, nil
}

func (f *acceptanceReader) numbers() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.nums)
}

func (r *rig) wantAcceptance(key store.SubjectKey) {
	r.t.Helper()
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error { return loop.WantReread(ctx, tx, key) }); err != nil {
		r.t.Fatal(err)
	}
}

func acceptanceRig(t *testing.T, mk storeMaker, fence loop.Fence, fr loop.AcceptanceRereader) *rig {
	t.Helper()
	return newRig(t, mk, func(o *rigOpts) {
		o.accept, o.fence, o.recheck = fr, fence, 30*time.Second
		o.cfg = loop.Config{MaxAttempts: 3, BackoffBase: time.Second, BackoffMax: time.Second}
	})
}

func TestEvents_AcceptanceSubjectReachesRereader(t *testing.T) { // PIP-3
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		fr := &acceptanceReader{}
		r := acceptanceRig(t, mk, nil, fr)
		r.wantAcceptance(loop.AcceptanceSubject(forgeName, r.repo, 5))
		r.drain()
		if got := fr.numbers(); !slices.Equal(got, []int{5}) {
			t.Fatalf("RereadAcceptance calls = %v, want [5]", got)
		}
		if fr.acted != 1 {
			t.Errorf("the returned function ran %d times", fr.acted)
		}
		r.wantSettled()
	})
}

func TestEvents_AcceptanceLegacyKeyIsNotRead(t *testing.T) { // PIP-3
	t.Parallel()
	fr := &acceptanceReader{}
	r := acceptanceRig(t, memOnly, nil, fr)
	for _, id := range []string{"5", "n05", "n0", "nx"} {
		r.wantAcceptance(store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "acceptance", ID: id})
	}
	r.drain()
	if got := fr.numbers(); len(got) != 0 {
		t.Fatalf("a non-canonical key reached the rereader: %v", got)
	}
	r.wantSettled()
}

func TestEvents_AcceptanceNilKeepsPlaceholder(t *testing.T) { // PIP-3
	t.Parallel()
	r := acceptanceRig(t, memOnly, nil, nil)
	r.wantAcceptance(loop.AcceptanceSubject(forgeName, r.repo, 5))
	r.drain()
	r.wantSettled()
}

func TestEvents_HaltFencesAcceptanceSubject(t *testing.T) { // SEC-6
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		fence := &fakeFence{halted: true}
		fr := &acceptanceReader{}
		r := acceptanceRig(t, mk, fence, fr)
		r.wantAcceptance(loop.AcceptanceSubject(forgeName, r.repo, 5))
		for range 9 {
			r.drain()
			r.clock.Advance(time.Minute)
		}
		if got := fr.numbers(); len(got) != 0 {
			t.Fatalf("RereadAcceptance ran %v while halted", got)
		}
		for key, attempts := range r.probeAttempts() {
			if attempts != 0 {
				t.Errorf("%s has %d attempts after halted rounds, want 0", key, attempts)
			}
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v", dead)
		}
		fence.set(false)
		r.clock.Advance(time.Minute)
		r.drain()
		if got := fr.numbers(); !slices.Equal(got, []int{5}) {
			t.Fatalf("after the resume: %v", got)
		}
		r.wantSettled()
	})
}

func TestEvents_AcceptanceDeferralIsNotAnAttempt(t *testing.T) { // SEC-6, PIP-3
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		deferral := &loop.RetryError{After: time.Minute, Deferred: true, Err: loop.ErrHalted}
		// Far more deferrals than MaxAttempts: none may count.
		fr := &acceptanceReader{errs: []error{deferral, deferral, deferral, deferral, deferral, deferral}}
		r := acceptanceRig(t, mk, nil, fr)
		r.wantAcceptance(loop.AcceptanceSubject(forgeName, r.repo, 5))
		for range 6 {
			r.drain()
			r.clock.Advance(2 * time.Minute)
		}
		if got := fr.numbers(); len(got) < 4 {
			t.Fatalf("the item was not retried after a deferral: %v", got)
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("a deferral dead-lettered the item: %v", dead)
		}
		for range 3 {
			r.drain()
			r.clock.Advance(2 * time.Minute)
		}
		if fr.acted != 1 {
			t.Errorf("after the deferrals the function ran %d times, want 1", fr.acted)
		}
		r.wantSettled()
	})
}

func TestEvents_IssuesEventWakesAcceptanceSubject(t *testing.T) { // PIP-3
	t.Parallel()
	issueKey := func(r *rig) store.SubjectKey {
		return store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "issue", ID: "n5"}
	}
	t.Run("with an acceptance reader both subjects are wanted", func(t *testing.T) {
		t.Parallel()
		fr := &acceptanceReader{}
		r := acceptanceRig(t, memOnly, nil, fr)
		r.deliverHint("d1", r.hint("issues", forge.EventSubject{ID: "900", Number: "5"}))
		r.drain()
		if got := fr.numbers(); !slices.Equal(got, []int{5}) {
			t.Errorf("RereadAcceptance calls = %v, want [5]", got)
		}
		if _, ok := r.subjectOf(loop.AcceptanceSubject(forgeName, r.repo, 5)); !ok {
			t.Error("no acceptance subject")
		}
		if _, ok := r.subjectOf(issueKey(r)); !ok {
			t.Error("no issue subject")
		}
	})
	t.Run("without one only the issue subject is wanted", func(t *testing.T) {
		t.Parallel()
		r := acceptanceRig(t, memOnly, nil, nil)
		r.deliverHint("d1", r.hint("issues", forge.EventSubject{ID: "900", Number: "5"}))
		r.drain()
		if _, ok := r.subjectOf(loop.AcceptanceSubject(forgeName, r.repo, 5)); ok {
			t.Error("an acceptance subject was wanted with no reader")
		}
		if _, ok := r.subjectOf(issueKey(r)); !ok {
			t.Error("no issue subject")
		}
	})
	t.Run("an ID-only hint wakes no acceptance subject", func(t *testing.T) {
		t.Parallel()
		fr := &acceptanceReader{}
		r := acceptanceRig(t, memOnly, nil, fr)
		r.deliverHint("d1", r.hint("issues", forge.EventSubject{ID: "900"}))
		r.drain()
		if got := fr.numbers(); len(got) != 0 {
			t.Errorf("a legacy hint woke %v", got)
		}
	})
}

// subjectLog wraps a store so each transaction records the subjects it reads, in order.
type subjectLog struct {
	store.Store
	mu   sync.Mutex
	keys []store.SubjectKey
}

func (l *subjectLog) Tx(ctx context.Context, fn func(ctx context.Context, tx store.Txn) error) error {
	return l.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		return fn(ctx, &subjectTxn{Txn: tx, log: l})
	})
}

type subjectTxn struct {
	store.Txn
	log *subjectLog
}

func (t *subjectTxn) GetSubject(ctx context.Context, key store.SubjectKey) (store.Subject, error) {
	t.log.mu.Lock()
	t.log.keys = append(t.log.keys, key)
	t.log.mu.Unlock()
	return t.Txn.GetSubject(ctx, key)
}

func TestEvents_IssueSubjectBeforeAcceptance(t *testing.T) { // NFR-5, P6
	t.Parallel()
	var sl *subjectLog
	fr := &acceptanceReader{}
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.accept = fr
		o.wrap = func(st store.Store) store.Store { sl = &subjectLog{Store: st}; return sl }
	})
	r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
	// Only the delivery's own transaction is of interest: stop before the re-reads run.
	if _, err := r.lp.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	want := []string{"issue", "acceptance"}
	var got []string
	for _, k := range sl.keys {
		if k.ID == "n5" {
			got = append(got, k.Type)
		}
	}
	if len(got) < 2 || !slices.Equal(got[:2], want) {
		t.Fatalf("subjects taken for n5 = %v, want the issue's before the acceptance subject (%v first)", got, want)
	}
}
