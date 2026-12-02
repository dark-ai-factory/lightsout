// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
	"github.com/elliott-davis/lightsout/internal/acceptance/dispatch"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// ---- a rig on the production pool ----

// lateRunner is the pool's runner, set after the rig exists. It counts started and finished runs.
type lateRunner struct {
	mu       sync.Mutex
	rn       dispatch.Runner
	started  atomic.Int64
	finished atomic.Int64
}

func (l *lateRunner) Run(ctx context.Context, job acceptance.Job) error {
	l.mu.Lock()
	rn := l.rn
	l.mu.Unlock()
	l.started.Add(1)
	defer l.finished.Add(1)
	return rn.Run(ctx, job)
}

func (l *lateRunner) set(rn dispatch.Runner) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rn = rn
}

// runnerFunc is a dispatch.Runner function.
type runnerFunc func(ctx context.Context, job acceptance.Job) error

func (f runnerFunc) Run(ctx context.Context, job acceptance.Job) error { return f(ctx, job) }

// haltFunc is a dispatch.Halt function.
type haltFunc func(ctx context.Context) (bool, error)

func (f haltFunc) HaltedNow(ctx context.Context) (bool, error) { return f(ctx) }

// poolRef is the scheduler's Dispatcher and Admission: it forwards to the current pool, so a test can restart the pool.
type poolRef struct{ cur atomic.Pointer[dispatch.Pool] }

func (p *poolRef) Dispatch(ctx context.Context, job acceptance.Job) error {
	return p.cur.Load().Dispatch(ctx, job)
}

func (p *poolRef) Admit(ctx context.Context) (func(), error) { return p.cur.Load().Admit(ctx) }

// poolRig is a rig whose Dispatcher and Admission are the production dispatch.Pool, with a runner of the test's choice.
// The rig's fake dispatcher (r.disp) is bypassed here, so attemptCalls, attemptJobs and runLatest do not apply to it.
type poolRig struct {
	*rig
	ref     *poolRef
	late    *lateRunner
	workers int
	cancel  context.CancelFunc
	done    chan struct{}
}

func (pr *poolRig) pool() *dispatch.Pool { return pr.ref.cur.Load() }

// startPool builds a pool and runs it until stop or the end of the test.
func (pr *poolRig) startPool() {
	pr.t.Helper()
	pool, err := dispatch.New(dispatch.Deps{
		Runner: pr.late, Logger: slog.New(slog.DiscardHandler), Clock: pr.now,
		Halt: haltFunc(func(ctx context.Context) (bool, error) { return pr.halt.HaltedNow(ctx) }),
	}, dispatch.Config{Workers: pr.workers})
	if err != nil {
		pr.t.Fatal(err)
	}
	pr.ref.cur.Store(pool)
	ctx, cancel := context.WithCancel(pr.t.Context())
	done := make(chan struct{})
	pr.cancel, pr.done = cancel, done
	go func() {
		defer close(done)
		_ = pool.Run(ctx)
	}()
	select {
	case <-pool.Ready():
	case <-time.After(10 * time.Second):
		pr.t.Fatal("the pool did not start")
	}
}

// stopPool ends the pool's Run and waits for it.
func (pr *poolRig) stopPool() {
	pr.cancel()
	<-pr.done
}

// newPoolRunnerRig builds the rig. mk makes the pool's runner once the rig exists.
func newPoolRunnerRig(t *testing.T, workers int, mk func(r *rig) dispatch.Runner, cfgMut func(*acceptance.Config)) *poolRig {
	t.Helper()
	pr := &poolRig{ref: &poolRef{}, late: &lateRunner{}, workers: workers}
	pr.rig = newRigCfg(t, func(d *acceptance.Deps) { d.Dispatcher, d.Admission = pr.ref, pr.ref }, cfgMut)
	pr.late.set(mk(pr.rig))
	pr.startPool()
	t.Cleanup(func() {
		pr.cancel()
		<-pr.done
	})
	return pr
}

// waitFinished waits until n runs of the pool's runner returned. The deadline is only a failsafe.
func (pr *poolRig) waitFinished(n int64) {
	pr.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for pr.late.finished.Load() < n {
		if time.Now().After(deadline) {
			pr.t.Fatalf("%d runs finished, want %d", pr.late.finished.Load(), n)
		}
		runtime.Gosched()
	}
}

// waitSettled waits until the current run's latest attempt is recorded or released and the pool's runner has returned from it. The deadline is only a failsafe.
func (pr *poolRig) waitSettled() {
	pr.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		a := pr.attempts()
		if len(a) > 0 && (a[len(a)-1].Recorded || a[len(a)-1].Released != "") && pr.late.started.Load() == pr.late.finished.Load() {
			return
		}
		if time.Now().After(deadline) {
			pr.t.Fatalf("attempts not settled: %+v, started %d, finished %d", a, pr.late.started.Load(), pr.late.finished.Load())
		}
		runtime.Gosched()
	}
}

// waitIdle waits until the pool holds no job. With one worker, a reservation fails while a job is queued or in flight.
func (pr *poolRig) waitIdle() {
	pr.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		release, err := pr.pool().Admit(pr.t.Context())
		if err == nil {
			release()
			return
		}
		if time.Now().After(deadline) {
			pr.t.Fatalf("the pool is not idle: %v", err)
		}
		runtime.Gosched()
	}
}

// blockingRunner enters, then blocks until its context ends: a runner stuck before Open.
func blockingRunner(entered chan<- acceptance.Job) dispatch.Runner {
	return runnerFunc(func(ctx context.Context, job acceptance.Job) error {
		entered <- job
		<-ctx.Done()
		return acceptance.ErrHalted
	})
}

// blockThenOpenRunner blocks on its first entry (a runner stuck before Open), and on later entries runs the real runner
// over a driver that reports the job it was given and then waits: the attempt is opened by a re-dispatch.
func blockThenOpenRunner(r *rig, entered, opened chan<- acceptance.Job) dispatch.Runner {
	var n atomic.Int64
	d := funcDriver(func(ctx context.Context, in acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
		opened <- in.Job
		<-ctx.Done()
		return acceptance.Report{}, ctx.Err()
	})
	rn := r.runnerFor(d, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, r.halt, 0)
	return runnerFunc(func(ctx context.Context, job acceptance.Job) error {
		if n.Add(1) == 1 {
			return blockingRunner(entered).Run(ctx, job)
		}
		return rn.Run(ctx, job)
	})
}

// wantReopenedOnce checks that the re-dispatched job opened the first attempt and the run still has one attempt.
func wantReopenedOnce(t *testing.T, pr *poolRig, first acceptance.Job, opened <-chan acceptance.Job) {
	t.Helper()
	again := recvJob(t, opened)
	if again.RunID != first.RunID || again.Attempt != first.Attempt {
		t.Errorf("re-dispatched (%s, %d), want (%s, %d)", again.RunID, again.Attempt, first.RunID, first.Attempt)
	}
	if a := pr.attempts(); len(a) != 1 || !a[0].Opened {
		t.Errorf("attempts = %+v, want exactly one, opened", a)
	}
}

func recvJob(t *testing.T, ch <-chan acceptance.Job) acceptance.Job {
	t.Helper()
	select {
	case j := <-ch:
		return j
	case <-time.After(10 * time.Second):
		t.Fatal("no job reached the runner")
		return acceptance.Job{}
	}
}

// retryRecords are the runner-retry audit records, oldest first.
func (r *rig) retryRecords() []map[string]string {
	var out []map[string]string
	es := r.acceptanceAudit("")
	for i := range es {
		if es[i].Attrs["basis"] == "runner-retry" {
			out = append(out, es[i].Attrs)
		}
	}
	return out
}

func (r *rig) attempts() []holdout.AttemptResult {
	r.t.Helper()
	res, err := r.ho.RunResult(r.t.Context(), "scheduler", r.row().Current.RunID)
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Attempts
}

// advanceToNextLook moves the clock to the feature's stored next look, if it is ahead.
func (r *rig) advanceToNextLook() {
	r.t.Helper()
	after, ok := r.openAfter(r.issue.Number)
	if !ok {
		r.t.Fatal("the feature has no next look")
	}
	if d := after.Sub(r.now()); d > 0 {
		r.clock.Advance(d)
	}
}

// ---- re-dispatch of an unopened grant ----

func TestScheduler_RedispatchesUnopenedGrantAfterFence(t *testing.T) { // PIP-15, P6, SEC-6
	t.Parallel()
	entered := make(chan acceptance.Job, 16)
	opened := make(chan acceptance.Job, 16)
	pr := newPoolRunnerRig(t, 1, func(r *rig) dispatch.Runner { return blockThenOpenRunner(r, entered, opened) }, nil)
	pr.startedRun()
	first := recvJob(t, entered)
	pr.halt.halted.Store(true)
	if err := pr.pool().Fence(t.Context()); err != nil {
		t.Fatal(err)
	}
	pr.waitFinished(1)
	pr.halt.halted.Store(false)
	pr.waitIdle()                 // the pool has dropped the finished job, so the next dispatch queues it again
	pr.clock.Advance(time.Minute) // PollEvery
	pr.mustReread()
	wantReopenedOnce(t, pr, first, opened)
	if n := len(pr.pager.all()); n != 0 {
		t.Errorf("%d pages, want none", n)
	}
	if n := len(pr.retryRecords()); n != 0 || pr.receipts("retry-2") != 0 {
		t.Errorf("%d runner-retry records and %d retry receipts, want none", n, pr.receipts("retry-2"))
	}
}

func TestScheduler_RedispatchesAfterPoolRestart(t *testing.T) { // P6
	t.Parallel()
	entered := make(chan acceptance.Job, 16)
	opened := make(chan acceptance.Job, 16)
	pr := newPoolRunnerRig(t, 1, func(r *rig) dispatch.Runner { return blockThenOpenRunner(r, entered, opened) }, nil)
	pr.startedRun()
	first := recvJob(t, entered)
	pr.stopPool() // the end of Pool.Run: the queue is gone
	pr.waitFinished(1)
	// With no pool running the dispatch is a deferral, not a failure.
	pr.clock.Advance(time.Minute)
	pr.mustReread()
	pr.startPool()
	pr.clock.Advance(time.Minute)
	pr.mustReread()
	wantReopenedOnce(t, pr, first, opened)
	if n := len(pr.retryRecords()); n != 0 {
		t.Errorf("%d retry records, want 0", n)
	}
}

func TestScheduler_HaltedRedispatchDoesNotFailOrSpam(t *testing.T) { // SEC-6, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	jobs, comments, audits := len(r.disp.all()), r.fg.comments.Load(), len(r.acceptanceAudit(""))
	r.halt.halted.Store(true)
	for i := range 10 {
		r.clock.Advance(time.Minute)
		if err := r.reread(); err != nil {
			t.Fatalf("poll %d while halted: %v", i, err)
		}
		if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(r.now().Add(time.Minute)) {
			t.Fatalf("poll %d: next look %v (%v), want now+PollEvery", i, after, ok)
		}
	}
	if n := len(r.disp.all()); n != jobs {
		t.Errorf("%d dispatches while halted, want none", n-jobs)
	}
	if n := len(r.retryRecords()); n != 0 || r.fg.comments.Load() != comments || len(r.acceptanceAudit("")) != audits {
		t.Errorf("%d runner-retry records, %d new receipts, %d new audit records while halted, want none",
			n, r.fg.comments.Load()-comments, len(r.acceptanceAudit(""))-audits)
	}
	r.halt.halted.Store(false)
	r.clock.Advance(time.Minute)
	r.mustReread()
	if n := len(r.disp.all()); n != jobs+1 {
		t.Errorf("%d dispatches after the resume, want one more than %d", n, jobs)
	}
}

func TestScheduler_UnopenedAttemptLooksAgainWithinPollEvery(t *testing.T) { // P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(r.now().Add(time.Minute)) {
		t.Errorf("next look after the start = %v (%v), want now+PollEvery, not the grant's expiry", after, ok)
	}
	for range 3 {
		r.clock.Advance(time.Minute)
		r.mustReread()
		if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(r.now().Add(time.Minute)) {
			t.Errorf("next look = %v (%v), want now+PollEvery", after, ok)
		}
	}
	if n, u := r.attemptCalls(1), len(r.disp.unique()); n != 4 || u != 1 {
		t.Errorf("%d dispatches of %d distinct jobs, want 4 of 1", n, u)
	}
}

// ---- halt credit ----

func TestScheduler_LongHaltDoesNotChargeUnopenedGrant(t *testing.T) { // PIP-15, P6, SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	for i := 1; i <= 3; i++ { // more than MaxAttempts
		r.halt.halted.Store(true)
		r.clock.Advance(61 * time.Minute) // past GrantTTL
		r.halt.halted.Store(false)
		r.mustReread()
		v := r.wantState("retrying")
		if v.Current.Attempt != i+1 || len(v.Current.HaltFenced) != i {
			t.Fatalf("round %d: attempt %d, halt-fenced %v", i, v.Current.Attempt, v.Current.HaltFenced)
		}
		recs := r.retryRecords()
		last := recs[len(recs)-1]
		if last["charged"] != "0" || last["halt_fenced"] != "true" {
			t.Errorf("round %d: retry record %v, want charged=0 and halt_fenced=true", i, last)
		}
	}
	if n := len(r.pager.all()); n != 0 {
		t.Errorf("%d pages, want none", n)
	}
}

func TestScheduler_AdoptedGrantWithoutHaltRevisionIsCharged(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.failedPass() // attempt 2 is granted, the row is not saved
	r.haltBlip()
	r.mustReread() // adopts attempt 2: the row holds no halt revision for it
	r.clock.Advance(61 * time.Minute)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_FailedPassLosesHaltCredit(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.halt.halted.Store(true)
	r.clock.Advance(61 * time.Minute)
	r.halt.halted.Store(false)
	r.failedPass() // attempt 2 is granted, the row is not saved
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 2 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 2 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "1"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

// failedPass makes the next pass fail after IssueGrant (the dispatcher is down), so the store holds a grant the row does
// not name.
func (r *rig) failedPass() {
	r.t.Helper()
	r.disp.err = errors.New("the dispatcher is down")
	err := r.reread()
	r.disp.err = nil
	if err == nil {
		r.t.Fatal("a failed dispatch did not fail the re-read")
	}
}

// releaseUnavailable opens attempt n as its runner and releases it unavailable.
func (r *rig) releaseUnavailable(n int) {
	r.t.Helper()
	jobs := r.disp.all()
	for i := range jobs {
		job := &jobs[i]
		if job.Attempt != n {
			continue
		}
		cred := holdout.Credential("runner:" + job.Assignment)
		if _, err := r.ho.Open(r.t.Context(), cred, job.RunID, n); err != nil {
			r.t.Fatal(err)
		}
		if err := r.ho.ReleaseAttempt(r.t.Context(), cred, job.RunID, n, holdout.ReleaseUnavailable); err != nil {
			r.t.Fatal(err)
		}
		return
	}
	r.t.Fatalf("attempt %d was never dispatched", n)
}

// lastRetry is the charged, released and halt_fenced attributes of the newest runner-retry record.
func (r *rig) lastRetry() map[string]string {
	r.t.Helper()
	recs := r.retryRecords()
	if len(recs) == 0 {
		r.t.Fatal("no runner-retry record")
	}
	out := map[string]string{}
	for _, k := range []string{"charged", "released", "halt_fenced"} {
		if v, ok := recs[len(recs)-1][k]; ok {
			out[k] = v
		}
	}
	return out
}

// haltBlip is a halt that starts and ends between two passes.
func (r *rig) haltBlip() {
	r.halt.halted.Store(true)
	r.halt.halted.Store(false)
}

func TestScheduler_FailedPassLosesHaltCreditWhenNextIsDead(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.halt.halted.Store(true)
	r.clock.Advance(61 * time.Minute)
	r.halt.halted.Store(false)
	r.failedPass()
	r.clock.Advance(61 * time.Minute)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_FailedPassLosesHaltCreditWhenNextWasReleased(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.halt.halted.Store(true)
	r.clock.Advance(61 * time.Minute)
	r.halt.halted.Store(false)
	r.failedPass()
	r.releaseUnavailable(2)
	r.clock.Advance(2 * time.Minute) // the retry backoff after attempt 2 (two charged)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2", "released": "unavailable"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_TwoFailedPassesLoseHaltCredit(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.halt.halted.Store(true)
	r.clock.Advance(61 * time.Minute)
	r.halt.halted.Store(false)
	r.failedPass() // attempt 2
	r.clock.Advance(61 * time.Minute)
	r.failedPass() // attempt 3
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_AdoptionWithoutHaltChargesEarlierAttempt(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute) // no halt anywhere
	r.failedPass()
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 2 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 2 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "1"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_ReleasedAttemptIsNotCreditedAfterAFailedPass(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.releaseUnavailable(1)
	r.clock.Advance(time.Minute) // the retry backoff
	r.failedPass()               // attempt 2 is granted, the row is not saved
	r.haltBlip()
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 2 || slices.Contains(v.Current.HaltFenced, 1) {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 2 with attempt 1 charged", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "1", "released": "unavailable"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_AdoptedRowWithoutGrantHaltIsNotCredited(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.failedPass()
	r.mustReread() // adopts attempt 2: the row holds no grant halt revision for it
	r.clock.Advance(61 * time.Minute)
	r.failedPass() // attempt 3 is granted, the row still names attempt 2
	r.haltBlip()
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_AdoptedReleasedAttemptDoesNotWaitForReportBy(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.disp.err = errors.New("the dispatcher is down")
	if err := r.reread(); err == nil { // the grant is made and dispatched, the row is not saved
		t.Fatal("a failed dispatch did not fail the re-read")
	}
	r.disp.err = nil
	job := r.disp.all()[0]
	d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
		return acceptance.Report{}, acceptance.ErrDriverUnavailable
	})
	rn := r.runnerFor(d, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 0)
	if err := rn.Run(t.Context(), job); !errors.Is(err, acceptance.ErrDriverUnavailable) {
		t.Fatalf("run = %v, want ErrDriverUnavailable", err)
	}
	r.mustReread() // adopts the run, whose attempt is released
	if after, ok := r.openAfter(r.issue.Number); !ok || !after.Equal(r.now()) {
		t.Fatalf("next look after adopting a released attempt = %v (%v), want now", after, ok)
	}
	r.mustReread()               // waits only the retry backoff
	r.clock.Advance(time.Minute) // acceptance.DefaultRetryBackoff
	r.mustReread()
	if v := r.wantState("retrying"); v.Current.Attempt != 2 {
		t.Errorf("attempt %d, want 2 after the retry backoff alone", v.Current.Attempt)
	}
}

// ---- fenced releases ----

// blockingDriverRig is a pool rig whose runner is the real one over a driver that blocks until its context ends.
func blockingDriverRig(t *testing.T, entered chan<- acceptance.Job, cfgMut func(*acceptance.Config)) *poolRig {
	t.Helper()
	return newPoolRunnerRig(t, 2, func(r *rig) dispatch.Runner {
		d := funcDriver(func(ctx context.Context, in acceptance.DriverInput, _ *holdout.Reader) (acceptance.Report, error) {
			entered <- in.Job
			<-ctx.Done()
			return acceptance.Report{}, ctx.Err()
		})
		return r.runnerFor(d, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, r.halt, 0)
	}, cfgMut)
}

// fenceAndReread fences the pool while attempt n is in the driver, checks the release and re-reads without moving the
// clock.
func fenceAndReread(t *testing.T, pr *poolRig, entered <-chan acceptance.Job, n int) {
	t.Helper()
	job := recvJob(t, entered)
	if job.Attempt != n {
		t.Fatalf("job is attempt %d, want %d", job.Attempt, n)
	}
	if err := pr.pool().Fence(t.Context()); err != nil {
		t.Fatal(err)
	}
	pr.waitFinished(int64(n))
	if a := pr.attempts(); len(a) != n || a[n-1].Released != holdout.ReleaseFenced {
		t.Fatalf("attempts = %+v, want attempt %d released fenced", a, n)
	}
	pr.mustReread()
}

func TestScheduler_FencedReleaseIsNotCharged(t *testing.T) { // PIP-15, P6, SEC-6
	t.Parallel()
	entered := make(chan acceptance.Job, 16)
	pr := blockingDriverRig(t, entered, nil)
	pr.startedRun()
	start := pr.now()
	for n := 1; n <= pr.cfg.MaxAttempts+1; n++ {
		fenceAndReread(t, pr, entered, n)
		v := pr.wantState("retrying")
		if v.Current.Attempt != n+1 {
			t.Fatalf("after fenced attempt %d: current attempt %d", n, v.Current.Attempt)
		}
		recs := pr.retryRecords()
		if last := recs[len(recs)-1]; last["charged"] != "0" || last["released"] != "fenced" {
			t.Errorf("retry record %v, want charged=0 and released=fenced", last)
		}
	}
	if !pr.now().Equal(start) {
		t.Error("the clock moved")
	}
	if len(pr.pager.all()) != 0 || len(pr.repairs.all()) != 0 || pr.row().Repairs != 0 {
		t.Errorf("pages %d, repairs %d", len(pr.pager.all()), len(pr.repairs.all()))
	}
}

func TestScheduler_FencedReleasesPastCapArePaged(t *testing.T) { // P6
	t.Parallel()
	entered := make(chan acceptance.Job, 16)
	pr := blockingDriverRig(t, entered, func(c *acceptance.Config) { c.MaxFencedAttempts = 2 })
	pr.startedRun()
	// Two attempts are not charged and three are: the page comes after the fifth fence.
	for n := 1; n <= 4; n++ {
		fenceAndReread(t, pr, entered, n)
		pr.wantState("retrying")
		if len(pr.pager.all()) != 0 {
			t.Fatalf("paged after fenced attempt %d", n)
		}
	}
	fenceAndReread(t, pr, entered, 5)
	v := pr.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.Repairs != 0 {
		t.Errorf("wait reason %q, repairs %d", v.WaitReason, v.Repairs)
	}
	if pages := pr.pager.all(); len(pages) != 1 || pages[0].Reason != acceptance.ReasonRunnerUnavailable {
		t.Errorf("pages = %+v", pages)
	}
	found := false
	for _, c := range pr.comments() {
		found = found || strings.Contains(c.Body, "No runner reported after 3 attempts")
	}
	if !found {
		t.Error("the runner-gone receipt does not say the charged count (3)")
	}
}

func TestScheduler_StoreHaltRefusalReleasesAttempt(t *testing.T) { // SEC-6, PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	w := &countingWaker{Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}}
	r.driver.script(allPass())
	err := r.runnerWith(haltOnRecordStore{RunnerStore: r.ho, r: r}, w).Run(t.Context(), job)
	if !errors.Is(err, acceptance.ErrHalted) || !errors.Is(err, holdout.ErrHalted) {
		t.Fatalf("error = %v, want ErrHalted and holdout.ErrHalted", err)
	}
	if a := r.attempts()[0]; a.Recorded || a.Released != holdout.ReleaseFenced {
		t.Errorf("attempt = %+v, want nothing recorded and released fenced", a)
	}
	r.halt.halted.Store(false)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 2 {
		t.Errorf("attempt = %d, want 2", v.Current.Attempt)
	}
	recs := r.retryRecords()
	if last := recs[len(recs)-1]; last["charged"] != "0" || last["released"] != "fenced" {
		t.Errorf("retry record %v, want charged=0", last)
	}
}

// ---- charged releases and backoff ----

func TestScheduler_ShortOutageRecoversWithBackoff(t *testing.T) { // P6, PIP-15
	t.Parallel()
	var start time.Time
	pr := newPoolRunnerRig(t, 2, func(r *rig) dispatch.Runner {
		d := funcDriver(func(context.Context, acceptance.DriverInput, *holdout.Reader) (acceptance.Report, error) {
			if r.now().Before(start.Add(2 * time.Minute)) {
				return acceptance.Report{}, acceptance.ErrDriverUnavailable
			}
			return allPass().report, nil
		})
		return r.runnerFor(d, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, r.halt, 0)
	}, nil)
	start = pr.now()
	pr.startedRun()
	for i := 0; ; i++ {
		if i == 6 {
			t.Fatalf("not passed after %d looks: attempts %+v", i, pr.attempts())
		}
		pr.waitSettled()
		pr.mustReread() // the wake after the release or the record
		if pr.row().State == "passed" {
			break
		}
		pr.advanceToNextLook() // the retry backoff
		pr.mustReread()        // grants and dispatches the next attempt
	}
	pr.wantState("passed")
	a := pr.attempts()
	if len(a) != 3 || a[0].Released != holdout.ReleaseUnavailable || a[1].Released != holdout.ReleaseUnavailable ||
		!a[2].Recorded || !a[2].Passed || a[2].Released != "" {
		t.Errorf("attempts %+v, want two unavailable releases then a recorded pass", a)
	}
	// Attempt 1 is released at start with a 1x backoff, attempt 2 a backoff later with 2x: 3x in all.
	if got, want := pr.now().Sub(start), acceptance.DefaultRetryBackoff*3; got != want {
		t.Errorf("clock moved %v, want %v", got, want)
	}
	if len(pr.pager.all()) != 0 || len(pr.repairs.all()) != 0 || pr.row().Repairs != 0 {
		t.Errorf("pages %d, repairs %d, want none", len(pr.pager.all()), len(pr.repairs.all()))
	}
}

func TestScheduler_ReleasedAttemptUnblocksSuccessorApproval(t *testing.T) { // INT-9, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	job := r.disp.all()[0]
	cred := holdout.Credential("runner:" + job.Assignment)
	if _, err := r.ho.Open(t.Context(), cred, job.RunID, job.Attempt); err != nil {
		t.Fatal(err)
	}
	b := r.bundle(r.rev, intentV1, nil)
	b.Files[0].Bytes = append(b.Files[0].Bytes, " successor"...)
	next, err := r.ho.Propose(t.Context(), "qe", b)
	if err != nil {
		t.Fatal(err)
	}
	review := func() error {
		_, rerr := r.ho.Review(t.Context(), "reviewer", holdout.ReviewRequest{Suite: r.suite, Revision: next, IntentRevision: intentV1, Verdict: holdout.VerdictApprove})
		return rerr
	}
	if err = review(); !errors.Is(err, holdout.ErrState) {
		t.Fatalf("approval while the attempt may still record: %v, want ErrState", err)
	}
	if err = r.ho.ReleaseAttempt(t.Context(), cred, job.RunID, job.Attempt, holdout.ReleaseUnavailable); err != nil {
		t.Fatal(err)
	}
	if err = review(); err != nil {
		t.Fatalf("approval after the release, well before ReportBy: %v", err)
	}
	r.mustReread() // the run's suite revision is superseded: the run is abandoned and a new one starts
	if len(r.pager.all()) != 0 {
		t.Errorf("%d pages", len(r.pager.all()))
	}
}

func TestScheduler_ProposedSuccessorWaitsInsteadOfStarving(t *testing.T) { // PIP-15, INT-9, P6
	t.Parallel()
	// setup releases attempt 1 and proposes a successor that is not reviewed, then lets the retry backoff pass.
	setup := func(t *testing.T) (r *rig, first rowView, next holdout.Revision) {
		t.Helper()
		r = newRig(t)
		first = r.startedRun()
		r.releaseUnavailable(1)
		b := r.bundle(r.rev, intentV1, nil)
		b.Files[0].Bytes = append(b.Files[0].Bytes, " successor"...)
		next, err := r.ho.Propose(t.Context(), "qe", b)
		if err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(acceptance.DefaultRetryBackoff + time.Minute)
		grants, jobs := r.hc.grants.Load(), len(r.disp.all())
		r.mustReread()
		v := r.wantState("running")
		if v.Current == nil || v.Current.RunID != first.Current.RunID || v.Current.Verdict != "running" || v.WaitReason != "suite-not-eligible" {
			t.Fatalf("row = %+v (wait %q), want the same run running and waiting on suite-not-eligible", v.Current, v.WaitReason)
		}
		if len(r.disp.all()) != jobs {
			t.Errorf("%d jobs dispatched while the successor is pending", len(r.disp.all())-jobs)
		}
		if n := r.hc.grants.Load() - grants; n != 0 {
			t.Errorf("%d grant calls, want none while the successor is pending", n)
		}
		if len(r.pager.all()) != 0 {
			t.Errorf("%d pages", len(r.pager.all()))
		}
		return r, first, next
	}

	t.Run("approved", func(t *testing.T) {
		t.Parallel()
		r, first, next := setup(t)
		r.review(next, intentV1)
		r.mustReread()
		v := r.wantState("running")
		if v.Current.RunID == first.Current.RunID || v.Current.Basis != "suite-superseded" || v.Current.Record.SuiteRevision != string(next) {
			t.Errorf("current = %+v, want a new run on the successor with basis suite-superseded", v.Current)
		}
	})

	t.Run("rejected", func(t *testing.T) {
		t.Parallel()
		r, first, next := setup(t)
		_, err := r.ho.Review(t.Context(), "reviewer", holdout.ReviewRequest{
			Suite: r.suite, Revision: next, IntentRevision: intentV1, Verdict: holdout.VerdictReject,
			Mismatched: []string{"toggle"}, Reason: "unblock",
		})
		if err != nil {
			t.Fatal(err)
		}
		r.advanceToNextLook()
		r.mustReread()
		v := r.row()
		if v.Current == nil || v.Current.RunID != first.Current.RunID || v.Current.Attempt != 2 || v.Current.Record.SuiteRevision != string(r.rev) {
			t.Fatalf("current = %+v, want attempt 2 of the same run on the original revision", v.Current)
		}
		if a := r.attempts(); len(a) != 2 {
			t.Errorf("%d attempts, want 2", len(a))
		}
	})
}

func TestScheduler_SuccessorPendingWaitDoesNotPageAdmission(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	first := r.startedRun()
	r.releaseUnavailable(1)
	b := r.bundle(r.rev, intentV1, nil)
	b.Files[0].Bytes = append(b.Files[0].Bytes, " successor"...)
	if _, err := r.ho.Propose(t.Context(), "qe", b); err != nil {
		t.Fatal(err)
	}
	r.admit.refuse.Store(true)
	grants := r.hc.grants.Load()
	r.clock.Advance(acceptance.DefaultRetryBackoff + acceptance.DefaultAdmissionWait + time.Minute)
	r.mustReread()
	v := r.wantState("running")
	if v.Current == nil || v.Current.RunID != first.Current.RunID || v.WaitReason != "suite-not-eligible" {
		t.Fatalf("row = %+v (wait %q), want the same run waiting on suite-not-eligible", v.Current, v.WaitReason)
	}
	if n := len(r.pager.all()); n != 0 {
		t.Errorf("%d pages, want none", n)
	}
	if n := r.hc.grants.Load() - grants; n != 0 {
		t.Errorf("%d grant calls, want none", n)
	}
}

func TestScheduler_FirstGrantSuccessorPendingWaits(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.hc.failGrant = func(n int64) error {
		if n == 1 {
			return fmt.Errorf("holdout issue-grant: %w", holdout.ErrSuccessorPending)
		}
		return nil
	}
	r.mustReread()
	v := r.wantState("waiting")
	if v.WaitReason != "suite-not-eligible" || v.Current != nil {
		t.Fatalf("row = %+v (wait %q), want waiting on suite-not-eligible with no run", v.Current, v.WaitReason)
	}
	if n := len(r.disp.all()); n != 0 {
		t.Errorf("%d jobs dispatched", n)
	}
	if n := len(r.pager.all()); n != 0 {
		t.Errorf("%d pages", n)
	}
	r.hc.failGrant = nil
	r.advanceToNextLook()
	r.mustReread()
	v = r.wantState("running")
	if v.Current == nil || v.Current.Attempt != 1 {
		t.Fatalf("current = %+v, want a run at attempt 1", v.Current)
	}
}

func TestScheduler_PinsMismatchPagesAfterBackoff(t *testing.T) { // PIP-15, SEC-10, P6
	t.Parallel()
	r := newRigWith(t, func(d *acceptance.Deps) { d.Dispatcher = tamperDispatcher{d.Dispatcher} })
	start := r.now()
	r.startedRun()
	rn := r.runnerFor(r.driver, r.ho, acceptance.StoreWaker{Store: r.st, Forge: forgeName}, running{}, 0)
	for n := 1; n <= 3; n++ {
		jobs := r.disp.unique()
		job := jobs[len(jobs)-1]
		if job.Attempt != n {
			t.Fatalf("latest job is attempt %d, want %d", job.Attempt, n)
		}
		if err := rn.Run(t.Context(), job); !errors.Is(err, holdout.ErrDenied) {
			t.Fatalf("attempt %d: %v, want a denial", n, err)
		}
		if a := r.attempts(); a[n-1].Released != holdout.ReleasePins || a[n-1].Opened {
			t.Fatalf("attempt %d = %+v, want released pins and never opened", n, a[n-1])
		}
		for r.row().State != "blocked" && len(r.attempts()) == n {
			r.advanceToNextLook()
			r.mustReread()
			if r.now().Sub(start) > 10*time.Minute {
				t.Fatalf("no progress after %v", r.now().Sub(start))
			}
		}
	}
	v := r.wantState("blocked")
	if v.WaitReason != "runner-unavailable" || v.Repairs != 0 {
		t.Errorf("wait reason %q, repairs %d", v.WaitReason, v.Repairs)
	}
	if pages := r.pager.all(); len(pages) != 1 || pages[0].Reason != acceptance.ReasonRunnerUnavailable {
		t.Errorf("pages = %+v", pages)
	}
	bound := acceptance.DefaultRetryBackoff*3 + 3*time.Minute
	if d := r.now().Sub(start); d > bound || d >= 30*time.Minute {
		t.Errorf("the page took %v, want at most %v and well under GrantTTL", d, bound)
	}
}

// tamperDispatcher changes the artifact digest of every job: a job that is not the grant.
type tamperDispatcher struct{ acceptance.Dispatcher }

func (d tamperDispatcher) Dispatch(ctx context.Context, job acceptance.Job) error {
	job.ArtifactDigest = "sha256:" + strings.Repeat("9", 64)
	return d.Dispatcher.Dispatch(ctx, job)
}

func TestChargedAttempts(t *testing.T) { // PIP-15, P6
	t.Parallel()
	mk := func(causes ...holdout.ReleaseCause) holdout.RunResult {
		var res holdout.RunResult
		for i, c := range causes {
			res.Attempts = append(res.Attempts, holdout.AttemptResult{Number: i + 1, Released: c})
		}
		return res
	}
	const f, u, none = holdout.ReleaseFenced, holdout.ReleaseUnavailable, holdout.ReleaseCause("")
	cases := []struct {
		name      string
		res       holdout.RunResult
		haltFence []int
		maxFenced int
		want      int
	}{
		{"nothing", mk(), nil, 10, 0},
		{"every attempt counts", mk(none, none, none), nil, 10, 3},
		{"fenced releases are skipped", mk(f, f, none), nil, 10, 1},
		{"skipped up to the cap", mk(f, f, f, f), nil, 2, 2},
		{"the cap skips the earliest", mk(f, none, f, f), nil, 2, 2},
		{"halt-fenced numbers are skipped", mk(none, none, none), []int{1, 3}, 10, 1},
		{"released unavailable is charged", mk(u, u), nil, 10, 2},
		{"a number both fenced and halt-fenced is skipped once", mk(f, none), []int{1}, 10, 1},
		{"mixed causes", mk(f, u, none, f), []int{3}, 2, 2},
		{"the cap counts both kinds", mk(f, none, none), []int{2}, 1, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := acceptance.ChargedAttempts(tc.res, tc.haltFence, tc.maxFenced); got != tc.want {
				t.Errorf("charged = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestRunnerCredentials_SessionPerAssignment(t *testing.T) { // SEC-10, P6
	t.Parallel()
	h := acceptancetest.New(t, "o/r", 1, holdout.Bundle{
		Scenarios: []holdout.Binding{{ScenarioID: "toggle", Layer: "go", Entry: "e1", Private: []string{"p1"}}},
		Files:     []holdout.File{{Path: "t_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package t")}},
	})
	pins := acceptancetest.Pins{
		RunID: "run-1", SwitchKey: "k", CandidateSHA: strings.Repeat("a", 40),
		ArtifactDigest: "sha256:" + strings.Repeat("b", 64), SwitchConfigDigest: "sha256:" + strings.Repeat("c", 64),
	}
	j1 := h.Grant(pins, 1)
	c1, err := h.Credentials().RunnerCredential(t.Context(), "o/r", j1.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Store.Open(t.Context(), c1, j1.RunID, 1); err != nil {
		t.Fatal(err)
	}
	if err = h.Store.ReleaseAttempt(t.Context(), c1, j1.RunID, 1, holdout.ReleaseUnavailable); err != nil {
		t.Fatal(err)
	}
	j2 := h.Grant(pins, 2)
	c2, err := h.Credentials().RunnerCredential(t.Context(), "o/r", j2.Assignment)
	if err != nil {
		t.Fatal(err)
	}
	if c1 == c2 {
		t.Fatal("two assignments share a credential")
	}
	// Attempt 2, with its own session, opens although attempt 1 was opened and released. A session shared across
	// attempts would be refused as `session`.
	if _, err = h.Store.Open(t.Context(), c2, j2.RunID, 2); err != nil {
		t.Fatalf("attempt 2 of the run: %v", err)
	}
	if err = h.Store.ReleaseAttempt(t.Context(), c1, j1.RunID, 1, holdout.ReleaseUnavailable); err != nil {
		t.Errorf("a repeat of attempt 1's release by its own credential: %v", err)
	}
}

func TestScheduler_HaltAfterFailedPassDoesNotCreditReleasedNext(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.failedPass()
	r.releaseUnavailable(2)
	r.haltBlip()
	r.clock.Advance(time.Hour)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2", "released": "unavailable"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_HaltAfterFailedPassDoesNotCreditOnRetryPath(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.failedPass()
	r.haltBlip()
	r.clock.Advance(61 * time.Minute)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_HaltAfterFailedPassDoesNotCreditOnAdoptionPath(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.failedPass()
	r.haltBlip()
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 2 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 2 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "1"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_FailedPassWithoutHaltCharges(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.failedPass()
	r.clock.Advance(61 * time.Minute)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || len(v.Current.HaltFenced) != 0 {
		t.Fatalf("attempt %d, halt-fenced %v; want attempt 3 with no credit", v.Current.Attempt, v.Current.HaltFenced)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

func TestScheduler_ReleasedCauseSurvivesTwoFailedPasses(t *testing.T) { // PIP-15, P6, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.failedPass() // attempt 2
	r.releaseUnavailable(2)
	r.clock.Advance(10 * time.Minute)
	r.failedPass() // attempt 3
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 {
		t.Fatalf("attempt %d, want 3", v.Current.Attempt)
	}
	if diff := cmp.Diff(map[string]string{"charged": "2", "released": "unavailable"}, r.lastRetry()); diff != "" {
		t.Errorf("retry record (-want +got):\n%s", diff)
	}
}

// proposeSuccessor proposes a successor of parent with distinct private bytes.
func (r *rig) proposeSuccessor(parent holdout.Revision, tag string) holdout.Revision {
	r.t.Helper()
	b := r.bundle(parent, intentV1, nil)
	b.Files[0].Bytes = append(b.Files[0].Bytes, " "+tag...)
	rev, err := r.ho.Propose(r.t.Context(), "qe", b)
	if err != nil {
		r.t.Fatal(err)
	}
	return rev
}

// abandonedCount is how many run-abandoned audit records the scheduler wrote.
func (r *rig) abandonedCount() int {
	r.t.Helper()
	n := 0
	es := r.acceptanceAudit("")
	for i := range es {
		if es[i].Attrs["basis"] == "run-abandoned" {
			n++
		}
	}
	return n
}

func TestScheduler_IneligibleApprovedSuccessorAbandonsRun(t *testing.T) { // PIP-15, PIP-3, INT-9
	t.Parallel()
	r := newRig(t)
	first := r.startedRun()
	r.releaseUnavailable(1)
	next := r.proposeSuccessor(r.rev, "successor")
	r.review(next, intentV1)
	// The successor is approved but not eligible: its intent edit is pending.
	r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
	r.clock.Advance(acceptance.DefaultRetryBackoff + time.Minute)
	r.mustReread()
	v := r.row()
	if v.Current != nil && v.Current.RunID == first.Current.RunID && v.Current.Verdict == "running" {
		t.Fatalf("run %s still running, waiting on %q: want it abandoned, its revision is superseded", v.Current.RunID, v.WaitReason)
	}
	if v.WaitReason != "suite-not-eligible" {
		t.Errorf("wait reason = %q, want suite-not-eligible (the successor's intent edit is pending)", v.WaitReason)
	}
	if n := r.abandonedCount(); n != 1 {
		t.Errorf("%d run-abandoned records, want 1", n)
	}
}

func TestScheduler_UnreviewedGrandchildAbandonsRun(t *testing.T) { // PIP-15, PIP-3, INT-9
	t.Parallel()
	r := newRig(t)
	first := r.startedRun()
	r.releaseUnavailable(1)
	b := r.proposeSuccessor(r.rev, "b")
	r.review(b, intentV1)
	r.proposeSuccessor(b, "c") // the head, still unreviewed
	r.clock.Advance(acceptance.DefaultRetryBackoff + time.Minute)
	r.mustReread()
	v := r.row()
	if v.Current != nil && v.Current.RunID == first.Current.RunID && v.Current.Verdict == "running" {
		t.Fatalf("run %s still running: want it abandoned, because B superseded its revision", v.Current.RunID)
	}
	if v.WaitReason != "suite-not-eligible" {
		t.Errorf("wait reason = %q, want suite-not-eligible (waiting for the head)", v.WaitReason)
	}
	if n := r.abandonedCount(); n != 1 {
		t.Errorf("%d run-abandoned records, want 1", n)
	}
}

func TestScheduler_RetryGrantSuccessorPendingWaits(t *testing.T) { // PIP-15, INT-9
	t.Parallel()
	r := newRig(t)
	first := r.startedRun()
	r.releaseUnavailable(1)
	r.hc.failGrant = func(n int64) error {
		if n == 2 {
			return fmt.Errorf("holdout issue-grant: %w", holdout.ErrSuccessorPending)
		}
		return nil
	}
	jobs := len(r.disp.all())
	r.clock.Advance(acceptance.DefaultRetryBackoff + time.Minute)
	r.mustReread()
	v := r.wantState("running")
	if v.Current == nil || v.Current.RunID != first.Current.RunID || v.Current.Verdict != "running" || v.WaitReason != "suite-not-eligible" {
		t.Fatalf("row = %+v (wait %q), want the same run running and waiting on suite-not-eligible", v.Current, v.WaitReason)
	}
	if n := r.abandonedCount(); n != 0 {
		t.Errorf("%d run-abandoned records, want none", n)
	}
	if n := len(r.disp.all()) - jobs; n != 0 {
		t.Errorf("%d jobs dispatched, want none", n)
	}
	if n := len(r.pager.all()); n != 0 {
		t.Errorf("%d pages", n)
	}
	r.hc.failGrant = nil
	r.advanceToNextLook()
	r.mustReread()
	v = r.row()
	if v.Current == nil || v.Current.RunID != first.Current.RunID || v.Current.Attempt != 2 {
		t.Fatalf("current = %+v, want attempt 2 of the same run", v.Current)
	}
}
