// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// recordingObserver keeps what it was told, and what the feature row said inside the transaction.
type recordingObserver struct {
	mu    sync.Mutex
	got   []acceptance.PassObservation
	state []string
	err   error
}

func (o *recordingObserver) FeaturePassed(ctx context.Context, tx store.Txn, p acceptance.PassObservation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return o.err
	}
	row, err := tx.Get(ctx, store.KindAcceptance, "f:"+p.Node)
	if err != nil {
		return fmt.Errorf("the feature row is not in the transaction: %w", err)
	}
	o.state = append(o.state, string(row.Payload))
	o.got = append(o.got, p)
	return nil
}

func (o *recordingObserver) calls() []acceptance.PassObservation {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]acceptance.PassObservation(nil), o.got...)
}

func (o *recordingObserver) fail(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.err = err
}

func observedRig(t *testing.T) (*rig, *recordingObserver) {
	t.Helper()
	obs := &recordingObserver{}
	return newRigWith(t, func(d *acceptance.Deps) { d.PassObservers = []acceptance.PassObserver{obs} }), obs
}

func TestPassObserver_CalledOnceInPassTx(t *testing.T) { // PIP-3
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	want := []acceptance.PassObservation{{
		Repo: r.repo, Node: r.issue.NodeID, Number: r.issue.Number, RunID: r.row().Current.RunID,
		CandidateSHA: sha3, PlanRevision: planR1, IntentRevision: intentV1,
	}}
	if diff := cmp.Diff(want, obs.calls()); diff != "" {
		t.Fatalf("observations (-want +got):\n%s", diff)
	}
	if len(obs.state) != 1 || !containsState(obs.state[0], "passed") {
		t.Errorf("the observer saw the feature row %s, want it already passed in the transaction", obs.state)
	}
	// Later re-reads of the passed feature do not tell it again.
	r.mustReread()
	r.mustReread()
	if n := len(obs.calls()); n != 1 {
		t.Errorf("observer called %d times, want once", n)
	}
}

func containsState(payload, state string) bool {
	return strings.Contains(payload, `"state":"`+state+`"`)
}

func TestPassObserver_NotCalledUnlessPassedForGood(t *testing.T) { // PIP-3
	t.Parallel()
	t.Run("a pass for an older plan", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.plans.edit(func(v *intake.PlanView) {
			v.Revision = "plan-r2"
			v.Committed.PlanRevision = "plan-r2"
		})
		r.finishRun(allPass())
		r.wantState("passed")
		if n := len(obs.calls()); n != 0 {
			t.Errorf("observer called %d times for a pass under an old plan", n)
		}
	})
	t.Run("a pass with a new repair", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.repairMerge(103, sha4)
		r.mustReread()
		r.finishRun(allPass())
		if n := len(obs.calls()); n != 0 {
			t.Errorf("observer called %d times for a pass that does not cover a repair", n)
		}
	})
	t.Run("a failure and a repair", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.failAndRepair()
		if n := len(obs.calls()); n != 0 {
			t.Errorf("observer called %d times for a failure", n)
		}
		// The repaired run passes for good, and only then is the observer told.
		r.repairMerge(103, sha4)
		r.cands.set(candidateOf(sha4), nil)
		r.mustReread()
		r.finishRun(allPass())
		r.wantState("passed")
		if got := obs.calls(); len(got) != 1 || got[0].CandidateSHA != sha4 {
			t.Errorf("observations = %+v, want one at the repaired commit", got)
		}
	})
}

func TestPassObserver_ErrorRollsBackTheFeatureRow(t *testing.T) { // PIP-3
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	boom := errors.New("observer storage failed")
	obs.fail(boom)
	r.driver.script(allPass())
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	err := r.reread()
	if !errors.Is(err, boom) {
		t.Fatalf("reread err = %v, want the observer's error", err)
	}
	var re *loop.RetryError
	if errors.As(err, &re) {
		t.Errorf("a plain observer error became a deferral: %v", err)
	}
	if v := r.row(); v.State != "running" {
		t.Errorf("state = %q, want the row rolled back to running", v.State)
	}
	if len(r.openSet()) == 0 {
		t.Error("the open set lost the feature in a rolled back transaction")
	}
	obs.fail(nil)
	r.mustReread()
	r.wantState("passed")
	if n := len(obs.calls()); n != 1 {
		t.Errorf("observer called %d times after the retry", n)
	}
}

func TestPassObserver_DeferredDoesNotRerunHoldoutOrDuplicateReceipt(t *testing.T) { // PIP-3
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	obs.fail(fmt.Errorf("pending set is full: %w", acceptance.ErrObserverDeferred))
	r.driver.script(allPass())
	if err := r.runLatest(); err != nil {
		t.Fatal(err)
	}
	err := r.reread()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, acceptance.ErrObserverDeferred) {
		t.Fatalf("reread err = %v, want a deferral", err)
	}
	if v := r.row(); v.State != "running" {
		t.Errorf("state = %q, want the row rolled back to running", v.State)
	}
	grants, jobs, comments := r.hc.grants.Load(), len(r.disp.all()), r.fg.comments.Load()
	obs.fail(nil)
	r.mustReread()
	r.wantState("passed")
	if n := r.hc.grants.Load(); n != grants {
		t.Errorf("grants = %d, want %d: a second holdout run was started", n, grants)
	}
	if n := len(r.disp.all()); n != jobs {
		t.Errorf("jobs = %d, want %d", n, jobs)
	}
	if n := r.fg.comments.Load(); n != comments {
		t.Errorf("comments = %d, want %d: the receipt was posted twice", n, comments)
	}
	if n := len(obs.calls()); n != 1 {
		t.Errorf("observer called %d times", n)
	}
}
