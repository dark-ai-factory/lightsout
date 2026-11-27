// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// verifyReader is a fake loop.VerifyRereader.
type verifyReader struct {
	mu    sync.Mutex
	prs   []int
	repos int
	acted int
}

func (f *verifyReader) RereadPullRequest(_ context.Context, _ forge.RepoID, number int) (func(context.Context, store.Txn) error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs = append(f.prs, number)
	return func(context.Context, store.Txn) error {
		f.mu.Lock()
		f.acted++
		f.mu.Unlock()
		return nil
	}, nil
}

func (f *verifyReader) RereadRepo(context.Context, forge.RepoID) (func(context.Context, store.Txn) error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos++
	return func(context.Context, store.Txn) error { return nil }, nil
}

func (f *verifyReader) seen() (prs []int, repos int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.prs), f.repos
}

func withVerify(f loop.VerifyRereader) func(*rigOpts) { return func(o *rigOpts) { o.verify = f } }

func (r *rig) hint(event string, sub forge.EventSubject) forge.EventHint {
	return forge.EventHint{Event: event, Action: "synchronize", InstallationID: installation, RepositoryID: string(r.repo), Subject: sub}
}

func TestEvents_PRSubjectKeyedByNumber(t *testing.T) { // WI-18
	t.Parallel()
	fr := &verifyReader{}
	r := newRig(t, memOnly, withVerify(fr))
	r.deliverHint("d1", r.hint("pull_request", forge.EventSubject{ID: "9000", Number: "7"}))
	r.deliverHint("d2", r.hint("pull_request", forge.EventSubject{ID: "9001", Number: "007"})) // not canonical: the ID key
	r.drain()
	if _, ok := r.subjectOf(loop.PRSubject(forgeName, r.repo, 7)); !ok {
		t.Error("no pr/n7 subject")
	}
	if _, ok := r.subjectOf(store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "pr", ID: "9001"}); !ok {
		t.Error("a non-canonical number must keep the ID key")
	}
	if prs, _ := fr.seen(); !slices.Equal(prs, []int{7}) {
		t.Errorf("RereadPullRequest calls = %v, want [7]", prs)
	}
	if fr.acted != 1 {
		t.Errorf("the returned function ran %d times", fr.acted)
	}
}

func TestEvents_ReviewKeepsKeyAndWakesPR(t *testing.T) { // WI-18
	t.Parallel()
	fr := &verifyReader{}
	r := newRig(t, memOnly, withVerify(fr))
	r.deliverHint("d1", r.hint("pull_request_review", forge.EventSubject{ID: "55", Number: "7"}))
	r.drain()
	if _, ok := r.subjectOf(store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "review", ID: "55"}); !ok {
		t.Error("the review keeps its own subject")
	}
	if prs, _ := fr.seen(); !slices.Equal(prs, []int{7}) {
		t.Errorf("the pull request was not re-read: %v", prs)
	}
	// A review with no pull request number wakes nothing.
	fr2 := &verifyReader{}
	r2 := newRig(t, memOnly, withVerify(fr2))
	r2.deliverHint("d1", r2.hint("pull_request_review", forge.EventSubject{ID: "56", Number: "0"}))
	r2.drain()
	if prs, _ := fr2.seen(); len(prs) != 0 {
		t.Errorf("a review without a number woke %v", prs)
	}
}

func TestEvents_CheckEventsCoalesceIntoRepoVerify(t *testing.T) { // WI-18
	t.Parallel()
	fr := &verifyReader{}
	r := newRig(t, memOnly, withVerify(fr))
	sha := "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	for i, ev := range []string{"check_run", "check_suite", "workflow_job", "workflow_run", "merge_group", "push"} {
		sub := forge.EventSubject{SHA: sha}
		if ev == "push" || ev == "merge_group" {
			sub.Ref = "refs/heads/main"
		}
		r.deliverHint("d"+strconv.Itoa(i), r.hint(ev, sub))
	}
	for range 6 {
		r.drain()
		r.clock.Advance(time.Second)
	}
	if _, repos := fr.seen(); repos == 0 {
		t.Fatal("the repository pass never ran")
	}
	if _, ok := r.subjectOf(loop.VerifySubject(forgeName, r.repo)); !ok {
		t.Error("no verify/repo subject")
	}
	r.wantSettled()
}

func TestEvents_VerifyNilKeepsPlaceholder(t *testing.T) { // WI-18
	t.Parallel()
	r := newRig(t, memOnly, nil)
	r.deliverHint("d1", r.hint("pull_request", forge.EventSubject{ID: "9000", Number: "7"}))
	r.deliverHint("d2", r.hint("check_run", forge.EventSubject{SHA: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"}))
	r.drain()
	r.wantSettled()
	if _, ok := r.subjectOf(loop.VerifySubject(forgeName, r.repo)); ok {
		t.Error("a check event woke the repository pass with no verifier")
	}
}

func TestEvents_HaltDefersVerifySubjects(t *testing.T) { // SEC-6
	t.Parallel()
	fence := &fakeFence{halted: true}
	fr := &verifyReader{}
	r := newRig(t, memOnly, func(o *rigOpts) {
		o.verify, o.fence, o.recheck = fr, fence, 30*time.Second
		o.cfg = loop.Config{MaxAttempts: 3, BackoffBase: time.Second, BackoffMax: time.Second}
	})
	r.deliverHint("d1", r.hint("pull_request", forge.EventSubject{ID: "9000", Number: "7"}))
	r.deliverHint("d2", r.hint("check_run", forge.EventSubject{SHA: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"}))
	for range 9 {
		r.drain()
		r.clock.Advance(time.Minute)
	}
	if prs, repos := fr.seen(); len(prs) != 0 || repos != 0 || fr.acted != 0 {
		t.Fatalf("verify subjects were re-read while halted: %v, %d", prs, repos)
	}
	if dead := r.deadLetters(); len(dead) != 0 {
		t.Fatalf("dead letters %v", dead)
	}
	fence.set(false)
	r.clock.Advance(time.Minute)
	r.drain()
	if prs, _ := fr.seen(); !slices.Equal(prs, []int{7}) {
		t.Errorf("after the resume: %v", prs)
	}
}

func TestEvents_RulesetEventWakesRepoSubjectOnce_SEC2(t *testing.T) {
	t.Parallel()
	for _, ev := range []string{"repository_ruleset", "branch_protection_rule", "branch_protection_configuration"} {
		t.Run(ev, func(t *testing.T) {
			t.Parallel()
			fr := &verifyReader{}
			r := newRig(t, memOnly, withVerify(fr))
			r.deliverHint("d1", r.hint(ev, forge.EventSubject{ID: "77"}))
			for range 4 {
				r.drain()
				r.clock.Advance(time.Second)
			}
			if _, ok := r.subjectOf(store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "ruleset", ID: "77"}); !ok {
				t.Error("the event has no ruleset subject")
			}
			s, ok := r.subjectOf(loop.VerifySubject(forgeName, r.repo))
			if !ok || s.Wanted != 1 {
				t.Fatalf("verify subject = %+v (found %t), want wanted 1", s, ok)
			}
			if _, repos := fr.seen(); repos != 1 {
				t.Errorf("RereadRepo ran %d times, want 1", repos)
			}
			r.wantSettled()
		})
	}
}

func TestEvents_RulesetEventWithoutVerifySettles(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	r.deliverHint("d1", r.hint("repository_ruleset", forge.EventSubject{ID: "77"}))
	r.deliverHint("d2", r.hint("branch_protection_rule", forge.EventSubject{ID: "78"}))
	r.drain()
	r.wantSettled()
	if _, ok := r.subjectOf(loop.VerifySubject(forgeName, r.repo)); ok {
		t.Error("a ruleset event woke the repository pass with no verifier")
	}
}
