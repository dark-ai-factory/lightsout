// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/union"
)

func (r *rig) observe(f *feature, run string) error {
	return r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		return r.svc.FeaturePassed(ctx, tx, acceptance.PassObservation{
			Repo: r.repo, Node: f.issue.NodeID, Number: f.issue.Number, RunID: run, CandidateSHA: f.sha, PlanRevision: "plan-1", IntentRevision: "intent-1",
		})
	})
}

func (r *rig) schedVersion() store.Version {
	row, ok := r.rowRaw("sched:" + repoHex(r.repo))
	if !ok {
		return 0
	}
	return row.Version
}

func TestObserver_UpsertAndDeferAtCap(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxPending = 2 }})
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	c := r.newFeature("c", "prereq")
	r.pass(a, "run-a")
	v := r.schedVersion()
	// The same run again changes nothing.
	if err := r.observe(a, "run-a"); err != nil || r.schedVersion() != v {
		t.Fatalf("a repeat: %v, version %d -> %d", err, v, r.schedVersion())
	}
	// A new run of the feature makes it newly accepted again.
	if err := r.observe(a, "run-a2"); err != nil {
		t.Fatal(err)
	}
	if p := r.sched().Pending; len(p) != 1 || p[0].RunID != "run-a2" || p[0].Train != "" {
		t.Fatalf("pending = %+v", p)
	}
	r.pass(b, "run-b")
	// The third feature does not fit: the pass is deferred, and nothing is written or called.
	v = r.schedVersion()
	err := r.observe(c, "run-c")
	if !errors.Is(err, union.ErrPendingFull) || !errors.Is(err, acceptance.ErrObserverDeferred) {
		t.Fatalf("err = %v, want ErrPendingFull wrapping ErrObserverDeferred", err)
	}
	if r.schedVersion() != v || len(r.sched().Pending) != 2 {
		t.Error("a deferred observation wrote")
	}
	if len(r.pager.keys()) != 0 || r.fg.comments.Load() != 0 || r.fg.adds.Load() != 0 {
		t.Error("the observer made an external call")
	}
	// An already pending feature at the cap is still upserted.
	if err = r.observe(b, "run-b2"); err != nil {
		t.Errorf("upsert at the cap: %v", err)
	}
	// The page comes from the re-read, not the observer; the train drains the queue and the deferred pass lands.
	r.accepted.set(b.issue.Number, acceptance.Qualification{Passed: true, Reason: acceptance.QualQualified, RunID: "run-b2", CandidateSHA: b.sha})
	r.mustReread()
	if keys := r.pager.keys(); len(keys) == 0 || !slices.Contains(keys, "union-page:pending-full:"+r.sched().Epoch+":"+repoHex(r.repo)+":1") {
		t.Fatalf("pages = %v, want the pending-full page", keys)
	}
	r.ci(allSuccess)
	r.finishTrain()
	if len(r.sched().Pending) != 0 {
		t.Fatalf("pending = %+v", r.sched().Pending)
	}
	if err = r.observe(c, "run-c"); err != nil {
		t.Errorf("after the queue drained: %v", err)
	}
	if p := r.sched().Pending; len(p) != 1 || p[0].Node != c.issue.NodeID {
		t.Errorf("pending = %+v", p)
	}
}

func TestObserver_RefusesMalformedObservation(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	for name, o := range map[string]acceptance.PassObservation{
		"no node":   {Repo: r.repo, Number: a.issue.Number, RunID: "r"},
		"no run":    {Repo: r.repo, Node: a.issue.NodeID, Number: a.issue.Number},
		"no number": {Repo: r.repo, Node: a.issue.NodeID, RunID: "r"},
		"no repo":   {Node: a.issue.NodeID, Number: a.issue.Number, RunID: "r"},
		"long run":  {Repo: r.repo, Node: a.issue.NodeID, Number: a.issue.Number, RunID: string(make([]byte, 80))},
		"spaces":    {Repo: r.repo, Node: "a b", Number: 1, RunID: "r"},
	} {
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error { return r.svc.FeaturePassed(ctx, tx, o) })
		if err == nil || errors.Is(err, acceptance.ErrObserverDeferred) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestTask_WakesDueRepos(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	task := r.svc.Task()
	if task.Name != "union-poll" || task.Every != time.Minute {
		t.Fatalf("task = %s every %v", task.Name, task.Every)
	}
	wanted := func() int64 {
		var s store.Subject
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			var gerr error
			s, gerr = tx.GetSubject(ctx, loop.TrainSubject(forgeName, r.repo))
			return gerr
		})
		if errors.Is(err, store.ErrNotFound) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return s.Wanted
	}
	// No schedule row yet: the repository is woken.
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if wanted() != 1 {
		t.Fatalf("wanted = %d, want the first wake", wanted())
	}
	r.mustReread() // skipped: the next look is at the next slot
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if wanted() != 1 {
		t.Errorf("wanted = %d: a repository that is not due was woken", wanted())
	}
	r.clock.Advance(2 * time.Hour)
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if wanted() != 2 {
		t.Errorf("wanted = %d, want a wake once due", wanted())
	}
}

func TestObserver_FullQueuePagesOncePerFill(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxPending = 2 }})
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	r.ci(allSuccess)
	r.startTrain()
	r.finishTrain()
	if len(r.sched().Pending) != 0 {
		t.Fatalf("the train did not drain the queue: %+v", r.sched().Pending)
	}
	// Refill immediately, without an idle tick in between: draining the queue ended the first epoch.
	c := r.newFeature("c", "prereq")
	d := r.newFeature("d", "featA")
	r.pass(c, "run-c")
	r.pass(d, "run-d")
	r.tick()
	r.tick()
	distinct := map[string]bool{}
	for _, k := range r.pager.keys() {
		if strings.HasPrefix(k, "union-page:pending-full:") {
			distinct[k] = true
		}
	}
	if len(distinct) != 2 {
		t.Errorf("pending-full page keys = %v, want one for each time the queue filled", distinct)
	}
}
