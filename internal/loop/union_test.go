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

// trainReader is a fake loop.TrainRereader. It answers errs in order, then succeeds.
type trainReader struct {
	mu    sync.Mutex
	repos []forge.RepoID
	errs  []error
	acted int
}

func (f *trainReader) RereadTrain(_ context.Context, repo forge.RepoID) (func(context.Context, store.Txn) error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos = append(f.repos, repo)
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

func (f *trainReader) seen() []forge.RepoID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.repos)
}

func unionRig(t *testing.T, mk storeMaker, fence loop.Fence, tr loop.TrainRereader) *rig {
	t.Helper()
	return newRig(t, mk, func(o *rigOpts) {
		o.union, o.fence, o.recheck = tr, fence, 30*time.Second
		o.cfg = loop.Config{MaxAttempts: 3, BackoffBase: time.Second, BackoffMax: time.Second}
	})
}

func TestTrainSubject_Key(t *testing.T) { // PIP-11
	t.Parallel()
	got := loop.TrainSubject("github", "R_1")
	want := store.SubjectKey{Forge: "github", Repo: "R_1", Type: "train", ID: "repo"}
	if got != want {
		t.Errorf("TrainSubject = %+v, want %+v", got, want)
	}
}

func TestEvents_TrainSubjectReachesRereader(t *testing.T) { // PIP-11
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		fr := &trainReader{}
		r := unionRig(t, mk, nil, fr)
		r.wantAcceptance(loop.TrainSubject(forgeName, r.repo))
		r.drain()
		if got := fr.seen(); !slices.Equal(got, []forge.RepoID{r.repo}) {
			t.Fatalf("RereadTrain calls = %v, want the repository once", got)
		}
		if fr.acted != 1 {
			t.Errorf("the returned function ran %d times", fr.acted)
		}
		r.wantSettled()
	})
}

func TestEvents_TrainOtherIDIsNotRead(t *testing.T) { // PIP-11
	t.Parallel()
	fr := &trainReader{}
	r := unionRig(t, memOnly, nil, fr)
	r.wantAcceptance(store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "train", ID: "t:abc:1"})
	r.drain()
	if got := fr.seen(); len(got) != 0 {
		t.Fatalf("a non-repository train key reached the rereader: %v", got)
	}
	r.wantSettled()
}

func TestEvents_TrainNilKeepsPlaceholder(t *testing.T) { // PIP-11
	t.Parallel()
	r := unionRig(t, memOnly, nil, nil)
	r.wantAcceptance(loop.TrainSubject(forgeName, r.repo))
	r.drain()
	r.wantSettled()
}

func TestEvents_HaltFencesTrainSubject(t *testing.T) { // SEC-6
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		fence := &fakeFence{halted: true}
		fr := &trainReader{}
		r := unionRig(t, mk, fence, fr)
		r.wantAcceptance(loop.TrainSubject(forgeName, r.repo))
		for range 9 {
			r.drain()
			r.clock.Advance(time.Minute)
		}
		if got := fr.seen(); len(got) != 0 {
			t.Fatalf("RereadTrain ran %v while halted", got)
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v", dead)
		}
		fence.set(false)
		r.clock.Advance(time.Minute)
		r.drain()
		if got := fr.seen(); len(got) != 1 {
			t.Fatalf("after the resume: %v", got)
		}
		r.wantSettled()
	})
}

func TestEvents_TrainDeferralIsNotAnAttempt(t *testing.T) { // PIP-11
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		deferral := &loop.RetryError{After: time.Minute, Deferred: true, Err: loop.ErrHalted}
		fr := &trainReader{errs: []error{deferral, deferral, deferral, deferral, deferral, deferral}}
		r := unionRig(t, mk, nil, fr)
		r.wantAcceptance(loop.TrainSubject(forgeName, r.repo))
		for range 9 {
			r.drain()
			r.clock.Advance(2 * time.Minute)
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("a deferral dead-lettered the item: %v", dead)
		}
		if fr.acted != 1 {
			t.Errorf("after the deferrals the function ran %d times, want 1", fr.acted)
		}
		r.wantSettled()
	})
}
