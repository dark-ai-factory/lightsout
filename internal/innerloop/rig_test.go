// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package innerloop_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/innerloop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

const (
	testRepo   = forge.RepoID("123456789")
	testBranch = "main"
	identity   = "spiffe://factory/innerloop"
	build      = "factory-test-1"
)

var (
	sha1Hex = strings.Repeat("a", 40)
	sha2Hex = strings.Repeat("b", 40)
)

// storeMaker makes a store whose time comes from clock.
type storeMaker func(t *testing.T, clock func() time.Time) store.Store

func memStore(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	st, err := memstore.New(clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// fakeCI serves the green runs a test sets.
type fakeCI struct {
	mu    sync.Mutex
	green map[string]innerloop.GreenRun
	// onGreen, when set, runs inside Green before it returns, with no lock held, so a test can interleave another
	// operation between Accept's first read and its commit.
	onGreen func()
}

func (f *fakeCI) set(g innerloop.GreenRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.green == nil {
		f.green = map[string]innerloop.GreenRun{}
	}
	f.green[g.SHA] = g
}

func (f *fakeCI) Green(_ context.Context, _ forge.RepoID, sha string) (innerloop.GreenRun, error) {
	f.mu.Lock()
	hook := f.onGreen
	g, ok := f.green[sha]
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if ok {
		return g, nil
	}
	return innerloop.GreenRun{}, innerloop.ErrNotGreen
}

func (f *fakeCI) setOnGreen(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onGreen = fn
}

type rig struct {
	t   *testing.T
	st  store.Store
	ci  *fakeCI
	svc *innerloop.Service

	mu  sync.Mutex
	now time.Time
}

func (r *rig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func (r *rig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = r.now.Add(d)
}

func newRig(t *testing.T, mk storeMaker, cfg innerloop.Config) *rig {
	t.Helper()
	r := &rig{t: t, ci: &fakeCI{}, now: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
	r.st = mk(t, r.clock)
	svc, err := innerloop.New(innerloop.Deps{Store: r.st, CI: r.ci, Now: r.clock, Identity: identity, BuildVersion: build}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.svc = svc
	return r
}

func goodRecipe() innerloop.Recipe {
	return innerloop.Recipe{
		Repo: testRepo, Branch: testBranch, Source: innerloop.SourceDevcontainer,
		Steps: []innerloop.Step{{Phase: innerloop.PhaseSetup, Command: "make deps"}, {Phase: innerloop.PhaseTest, Command: "make test"}},
	}
}

// green registers a green run of sha on the recipe's branch, completed an hour ago.
func (r *rig) green(sha, ref string) innerloop.GreenRun {
	g := innerloop.GreenRun{SHA: sha, Branch: testBranch, RunRef: ref, CompletedAt: r.clock().Add(-time.Hour)}
	r.ci.set(g)
	return g
}

func (r *rig) repro(digest, sha, ref string) innerloop.Reproduction {
	return innerloop.Reproduction{RecipeDigest: digest, SHA: sha, GreenRunRef: ref, Session: "sess-1", Passed: true}
}

// propose proposes the good recipe and returns its digest.
func (r *rig) propose() string {
	r.t.Helper()
	d, err := r.svc.Propose(r.t.Context(), goodRecipe())
	if err != nil {
		r.t.Fatalf("Propose: %v", err)
	}
	return d
}

// accept proposes, makes the SHA green and accepts.
func (r *rig) accept() string {
	r.t.Helper()
	d := r.propose()
	r.green(sha1Hex, "run-1")
	if err := r.svc.Accept(r.t.Context(), testRepo, d, r.repro(d, sha1Hex, "run-1")); err != nil {
		r.t.Fatalf("Accept: %v", err)
	}
	return d
}

func (r *rig) entries() []audit.Entry {
	r.t.Helper()
	es, err := r.st.Decisions().Read(r.t.Context(), 1, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	return es
}
