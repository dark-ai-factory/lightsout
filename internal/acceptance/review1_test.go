// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// attemptJobs are the jobs dispatched for one attempt.
func (r *rig) attemptJobs(attempt int) int {
	n := 0
	jobs := r.disp.unique() // an unopened attempt is sent again on every pass: count distinct (run, attempt) pairs
	for i := range jobs {
		if jobs[i].Attempt == attempt {
			n++
		}
	}
	return n
}

// attemptCalls is how many times the dispatcher was called for the attempt, repeats included.
func (r *rig) attemptCalls(attempt int) int {
	n := 0
	jobs := r.disp.all()
	for i := range jobs {
		if jobs[i].Attempt == attempt {
			n++
		}
	}
	return n
}

func (r *rig) receipts(event string) int {
	n := 0
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, ":"+event+" -->") {
			n++
		}
	}
	return n
}

func (r *rig) auditBasis(basis string) int {
	n := 0
	es := r.acceptanceAudit("")
	for i := range es {
		if es[i].Attrs["basis"] == basis {
			n++
		}
	}
	return n
}

func (r *rig) qualReason() acceptance.Qualification {
	r.t.Helper()
	q, err := r.svc.Qualification(r.t.Context(), r.repo, r.issue.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	return q
}

func TestAcceptance_RetryDispatchFailureResumes(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.disp.err = errors.New("the dispatcher is down")
	if err := r.reread(); err == nil {
		t.Fatal("a failed dispatch did not fail the re-read")
	}
	if v := r.row(); v.Current.Attempt != 1 {
		t.Fatalf("the failed pass recorded attempt %d", v.Current.Attempt)
	}
	failed := r.attemptCalls(2)
	r.disp.err = nil
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 2 || !v.Current.Dispatched {
		t.Fatalf("run = %+v", v.Current)
	}
	if got := r.attemptCalls(2); got <= failed {
		t.Errorf("no attempt-2 job was dispatched after the failure (%d before, %d now)", failed, got)
	}
	if n := r.auditBasis("runner-retry"); n != 1 {
		t.Errorf("%d runner-retry records, want 1", n)
	}
	if n := r.receipts("retry-2"); n != 1 {
		t.Errorf("%d retry-2 receipts, want 1", n)
	}
	if n := r.hc.grants.Load(); n != 2 {
		t.Errorf("%d grants, want the first and one retry", n)
	}
}

func TestAcceptance_RetryAfterFailedRetryDoesNotWedge(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.disp.err = errors.New("the dispatcher is down")
	if err := r.reread(); err == nil {
		t.Fatal("a failed dispatch did not fail the re-read")
	}
	r.disp.err = nil
	r.clock.Advance(61 * time.Minute) // attempt 2 was granted and never recorded, and it lapsed too
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 3 || r.attemptJobs(3) == 0 {
		t.Fatalf("attempt = %d, jobs for 3 = %d; want attempt 3 granted and dispatched", v.Current.Attempt, r.attemptJobs(3))
	}
	r.clock.Advance(61 * time.Minute)
	r.mustReread()
	if v = r.wantState("blocked"); v.WaitReason != "runner-unavailable" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	r.mustReread()
	if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonRunnerUnavailable {
		t.Errorf("pages = %+v", got)
	}
	if n := r.hc.grants.Load(); n != 3 {
		t.Errorf("%d grants, want 3", n)
	}
}

func TestAcceptance_RetryHaltBetweenGrantAndDispatchResumes(t *testing.T) { // PIP-15, P6, SEC-6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.clock.Advance(61 * time.Minute)
	r.hc.afterGrant = func() { r.halt.halted.Store(true) }
	_, err := r.fn()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("error = %v, want a deferral", err)
	}
	if r.attemptJobs(2) != 0 {
		t.Fatal("a job was dispatched while halted")
	}
	r.hc.afterGrant = nil
	r.halt.halted.Store(false)
	r.mustReread()
	v := r.wantState("retrying")
	if v.Current.Attempt != 2 || r.attemptJobs(2) != 1 {
		t.Fatalf("attempt %d, %d jobs for attempt 2", v.Current.Attempt, r.attemptJobs(2))
	}
	if n := r.hc.grants.Load(); n != 2 {
		t.Errorf("%d grants, want 2", n)
	}
	if r.auditBasis("runner-retry") != 1 || r.receipts("retry-2") != 1 {
		t.Error("the retry was not recorded exactly once")
	}
}

func TestAcceptance_ReplanDoesNotLiftMergedWithoutPass(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.mergePR(150, "x", sha4, false)
	r.mustReread()
	r.wantState("blocked")
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.mustReread()
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	r.wantNoRun("a replan after a merge without a pass")
	if q := r.qualReason(); q.Passed {
		t.Errorf("qualification = %+v", q)
	}
	if got := len(r.pager.all()); got != 1 {
		t.Errorf("%d pages, want 1", got)
	}
	var receipt string
	for _, c := range r.comments() {
		if strings.Contains(c.Body, "merged without a published Verify pass") {
			receipt = c.Body
		}
	}
	mustNotContain(t, "the receipt", receipt, "lifts the block")
	mustContain(t, "the receipt", receipt, "a new plan revision does not lift it")
}

func TestRepair_CapSurvivesMergedWithoutPassAndReplan(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	r.repairMerge(103, sha4)
	r.mustReread()
	r.wantState("running")
	r.failAndRepair()
	r.repairMerge(104, strings.Repeat("9", 40))
	r.mustReread()
	r.finishRun(failing("toggle", "persist"))
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	grants := r.hc.grants.Load()
	jobs := len(r.disp.all())
	r.mergePR(105, "x", strings.Repeat("7", 40), false)
	r.mustReread()
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.mustReread()
	r.repairMerge(106, strings.Repeat("6", 40))
	r.mustReread()
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Errorf("wait reason = %q, want the earlier block kept", v.WaitReason)
	}
	if r.hc.grants.Load() != grants || len(r.disp.all()) != jobs {
		t.Error("a run started on a capped feature")
	}
	if q := r.qualReason(); q.Passed {
		t.Errorf("qualification = %+v", q)
	}
	if got := r.labels(); !slices.Equal(got, []string{"lightsout:acceptance-blocked"}) {
		t.Errorf("labels = %v", got)
	}
}

func TestAcceptance_PostPassMergeVoidsQualificationAndReruns(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	if q := r.qualReason(); !q.Passed {
		t.Fatalf("qualification = %+v", q)
	}
	r.repairMerge(103, sha4)
	if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualStaleCandidate {
		t.Fatalf("qualification = %+v, want the pass void before any re-read", q)
	}
	r.cands.set(candidateOf(sha4), nil)
	r.mustReread()
	v := r.wantState("running")
	if !slices.Contains(v.Current.Contains, sha4) || v.Current.Basis != "feature-merge" {
		t.Fatalf("run = %+v", v.Current)
	}
	r.finishRun(allPass())
	r.wantState("passed")
	if q := r.qualReason(); !q.Passed {
		t.Errorf("qualification = %+v, want the new pass to qualify", q)
	}
}

func TestAcceptance_UnprocessedOffenderVoidsQualification(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.halt.halted.Store(true)
	r.mergePR(103, "x", sha4, false)
	if _, err := r.fn(); !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("the re-read = %v, want it deferred", err)
	}
	if q := r.qualReason(); q.Passed {
		t.Errorf("qualification = %+v, want none with an unprocessed offender", q)
	}
}

func TestAcceptance_ClosedIssueDoesNotQualify(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualIssueClosed {
		t.Errorf("qualification = %+v", q)
	}
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	if q := r.qualReason(); !q.Passed {
		t.Errorf("qualification = %+v, want it back once reopened", q)
	}
}

func TestAcceptance_SupersededSuiteDuringDeadAttemptStartsNewRun(t *testing.T) { // PIP-3, P6
	t.Parallel()
	r := newRig(t)
	v := r.startedRun()
	job := r.disp.all()[0]
	if _, err := r.ho.Open(t.Context(), holdout.Credential("runner:"+job.Assignment), job.RunID, 1); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(31 * time.Minute)
	b := r.bundle(r.rev, intentV1, nil)
	b.Files[0].Bytes = append(b.Files[0].Bytes, " successor"...)
	rev2, err := r.ho.Propose(t.Context(), "qe", b)
	if err != nil {
		t.Fatal(err)
	}
	r.review(rev2, intentV1)
	r.mustReread()
	nv := r.wantState("running")
	if nv.Seq != 2 || nv.Current.RunID == v.Current.RunID || nv.Current.Record.SuiteRevision != string(rev2) {
		t.Fatalf("row = seq %d run %+v, want a new run on %s", nv.Seq, nv.Current, rev2)
	}
	if jobs := r.disp.all(); jobs[len(jobs)-1].RunID != nv.Current.RunID {
		t.Error("the new run was not dispatched")
	}
}

func TestAcceptance_PassUnderOldPlanSchedulesPlanChangeRun(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.finishRun(allPass())
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Fatalf("open set = %v, want the feature kept", r.openSet())
	}
	r.mustReread()
	v := r.wantState("running")
	if v.Current.Basis != "plan-change" {
		t.Errorf("basis = %q", v.Current.Basis)
	}
}

func TestAcceptance_ReplanDuringRepairStartsPlanChangeRun(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	r.plans.edit(func(v *intake.PlanView) {
		v.Revision = "plan-r2"
		v.Committed.PlanRevision = "plan-r2"
	})
	r.repairMerge(103, sha4)
	r.mustReread()
	v := r.wantState("running")
	if v.Current.Basis != "plan-change" {
		t.Errorf("basis = %q", v.Current.Basis)
	}
	var found bool
	for _, e := range r.acceptanceAudit("running") {
		found = found || e.Attrs["basis"] == "plan-change" && e.Attrs["plan_revision"] == "plan-r2"
	}
	if !found {
		t.Error("no plan-change record at plan-r2")
	}
}

func TestAcceptance_CrashThenRepairMergeDoesNotAdoptStaleRun(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	if _, err := r.fn(); err != nil { // grants and dispatches, then the transaction is lost
		t.Fatal(err)
	}
	crashed := r.disp.all()[0].RunID
	r.repairMerge(103, sha4)
	r.mustReread()
	v := r.wantState("running")
	if !slices.Contains(v.Current.Contains, sha4) {
		t.Errorf("contains = %v, want the new commit", v.Current.Contains)
	}
	if v.Current.RunID == crashed {
		t.Error("the run of a candidate that predates the merge was adopted")
	}
}

func TestAcceptance_DeletedOrTransferredIssueLeavesOpenSet(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Fatalf("open set = %v", r.openSet())
	}
	other, err := r.fg.AddRepo(t.Context(), "other", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.fg.TransferIssue(t.Context(), r.repo, r.issue.Number, other); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	if got := r.openSet(); slices.Contains(got, r.issue.Number) {
		t.Errorf("open set = %v, want the transferred issue gone", got)
	}
}

func TestAcceptance_PollContinuesPastFailingRepository(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	bad := forge.RepoID("owner/corrupt")
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, store.Row{Kind: store.KindAcceptance, ID: "open:" + string(bad), Repo: string(bad), SchemaVersion: 1, Payload: []byte(`{"v":1,"unknown":true}`)}, 0, "")
		return perr
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := acceptance.New(acceptance.Deps{
		Store: r.st, Forge: r.fg, Plans: r.plans, Intents: r.intents, Merges: r.merges, Holdouts: r.hc, Credentials: r.creds, Candidates: r.cands,
		Dispatcher: r.disp, Admission: r.admit, Repairs: r.repairs, Pager: r.pager, Halt: r.halt, RunnerHealth: r.health, Repos: staticRepos{string(bad), string(r.repo)},
		Clock: r.now, Logger: slog.New(slog.DiscardHandler),
	}, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(2 * time.Hour)
	before := r.wanted()
	if err := svc.Task().Run(t.Context()); err == nil {
		t.Fatal("the poll hid the failure of a repository")
	}
	if r.wanted() != before+1 {
		t.Errorf("wanted = %d, want the second repository's feature woken (was %d)", r.wanted(), before)
	}
}

func TestAcceptance_LedgerFullSyncsLabel(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	for i := range 70 {
		r.observe(200+i, "x", fmt.Sprintf("%040x", i+1), true)
	}
	r.mustReread()
	if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	if got := r.labels(); !slices.Equal(got, []string{"lightsout:acceptance-blocked"}) {
		t.Errorf("labels = %v", got)
	}
	if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonLedgerFull || got[0].Feature != r.issue.NodeID {
		t.Errorf("pages = %+v, want one ledger-full page", got)
	}
	r.mustReread()
	if got := r.pager.all(); len(got) != 1 {
		t.Errorf("a second re-read paged again: %+v", got)
	}
}

func TestAcceptance_UnreadableHaltKeepsCause(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t)
	r.mergeAll()
	r.halt.unreadable.Store(true)
	_, err := r.fn()
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("error = %v, want a deferral wrapping ErrHalted", err)
	}
	if !strings.Contains(err.Error(), "read halt state") || !strings.Contains(err.Error(), "the halt row cannot be read") {
		t.Errorf("error = %v, want the cause kept", err)
	}
	if r.hc.grants.Load() != 0 || len(r.disp.all()) != 0 {
		t.Error("a write was made")
	}
	run, err := acceptance.NewRunner(acceptance.RunnerDeps{
		Store: r.ho, Driver: r.driver, Waker: acceptance.StoreWaker{Store: r.st, Forge: forgeName}, Credentials: r.creds,
		Halt: r.halt, Clock: r.now, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = run.Run(t.Context(), acceptance.Job{RunID: "x", Attempt: 1, Assignment: "a", Repo: r.repo})
	if !errors.Is(err, acceptance.ErrHalted) || !strings.Contains(err.Error(), "the halt row cannot be read") {
		t.Errorf("runner error = %v", err)
	}
}

// snap is everything a re-read can write, to prove that a deferred one wrote nothing.
type snap struct {
	comments, adds, removes, grants, settles, jobs, pages, repairs int64
	row, open                                                      string
}

func (r *rig) snap() snap {
	r.t.Helper()
	s := snap{
		comments: r.fg.comments.Load(), adds: r.fg.adds.Load(), removes: r.fg.removes.Load(), grants: r.hc.grants.Load(),
		settles: r.hc.settles.Load(), jobs: int64(len(r.disp.unique())), pages: int64(len(r.pager.all())), repairs: int64(len(r.repairs.all())),
	}
	if raw, ok := r.rowRaw("f:" + r.issue.NodeID); ok {
		s.row = string(raw.Payload)
	}
	if raw, ok := r.rowRaw("open:" + string(r.repo)); ok {
		s.open = string(raw.Payload)
	}
	return s
}

// haltCase is one guarded write of the scheduler.
type haltCase struct {
	name string
	// lateHalt leaves the halt off until the setup's hook flips it, between the grant and the dispatch.
	lateHalt bool
	setup    func(r *rig)
	// allow is the write that happened before the halt, by design, and want checks the effect after the resume.
	allow func(before *snap, after snap)
	want  func(t *testing.T, r *rig, before snap)
}

func haltCases() []haltCase {
	return []haltCase{
		{
			name: "settle of a run",
			setup: func(r *rig) {
				r.startedRun()
				r.openFirstAttempt()
				g2 := r.issueSecondAttempt()
				r.driver.script(allPass())
				if err := r.runner.Run(r.t.Context(), g2); err != nil {
					r.t.Fatal(err)
				}
				r.clock.Advance(31 * time.Minute)
			},
			want: func(t *testing.T, r *rig, before snap) {
				t.Helper()
				if got := r.hc.settles.Load(); got != before.settles+1 {
					t.Errorf("settles = %d, want one more than %d", got, before.settles)
				}
				r.wantState("passed")
			},
		},
		{
			name:  "retry grant",
			setup: func(r *rig) { r.startedRun(); r.clock.Advance(61 * time.Minute) },
			want: func(t *testing.T, r *rig, before snap) {
				t.Helper()
				if r.hc.grants.Load() != before.grants+1 || r.attemptJobs(2) != 1 {
					t.Errorf("grants %d (was %d), jobs for attempt 2 %d", r.hc.grants.Load(), before.grants, r.attemptJobs(2))
				}
			},
		},
		{
			name: "retry dispatch", lateHalt: true,
			setup: func(r *rig) {
				r.startedRun()
				r.clock.Advance(61 * time.Minute)
				r.hc.afterGrant = func() { r.halt.halted.Store(true) }
			},
			allow: func(before *snap, after snap) { before.grants = after.grants },
			want: func(t *testing.T, r *rig, before snap) {
				t.Helper()
				if r.attemptJobs(2) != 1 || r.hc.grants.Load() != before.grants {
					t.Errorf("jobs for attempt 2 %d, grants %d (was %d)", r.attemptJobs(2), r.hc.grants.Load(), before.grants)
				}
			},
		},
	}
}

func haltPageCases() []haltCase {
	return []haltCase{
		{
			name: "repair-cap page",
			setup: func(r *rig) {
				r.startedRun()
				r.failAndRepair()
				r.repairMerge(103, sha4)
				r.mustReread()
				r.failAndRepair()
				r.repairMerge(104, strings.Repeat("9", 40))
				r.mustReread()
				r.driver.script(failing("toggle", "persist"))
				if err := r.runLatest(); err != nil {
					r.t.Fatal(err)
				}
			},
			want: func(t *testing.T, r *rig, _ snap) {
				t.Helper()
				if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonRepairCap {
					t.Errorf("pages = %+v", got)
				}
			},
		},
		{
			name: "runner-unavailable page",
			setup: func(r *rig) {
				r.startedRun()
				r.clock.Advance(61 * time.Minute)
				r.mustReread()
				r.clock.Advance(61 * time.Minute)
				r.mustReread()
				job := r.disp.all()[len(r.disp.all())-1]
				cred := holdout.Credential("runner:" + job.Assignment)
				if _, err := r.ho.Open(r.t.Context(), cred, job.RunID, job.Attempt); err != nil {
					r.t.Fatal(err)
				}
				// The runner could not report: it releases the third attempt. (An attempt that merely timed out during
				// the halt would be credited to it and not charged, so it would not page.)
				if err := r.ho.ReleaseAttempt(r.t.Context(), cred, job.RunID, job.Attempt, holdout.ReleaseUnavailable); err != nil {
					r.t.Fatal(err)
				}
			},
			want: func(t *testing.T, r *rig, _ snap) {
				t.Helper()
				if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonRunnerUnavailable {
					t.Errorf("pages = %+v", got)
				}
			},
		},
		{
			name: "merged-without-pass page",
			setup: func(r *rig) {
				r.mergePR(101, "a", sha1, true)
				r.mergePR(102, "b", sha2, false)
			},
			want: func(t *testing.T, r *rig, _ snap) {
				t.Helper()
				if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonMergedWithoutPass {
					t.Errorf("pages = %+v", got)
				}
			},
		},
		{
			name: "ledger-full page",
			setup: func(r *rig) {
				r.startedRun()
				r.finishRun(allPass())
				for i := range 70 {
					r.observe(200+i, "x", fmt.Sprintf("%040x", i+1), true)
				}
			},
			want: func(t *testing.T, r *rig, _ snap) {
				t.Helper()
				if got := r.pager.all(); len(got) != 1 || got[0].Reason != acceptance.ReasonLedgerFull {
					t.Errorf("pages = %+v", got)
				}
			},
		},
		{
			name: "wait receipt",
			setup: func(r *rig) {
				r.mergeAll()
				r.cands.set(acceptance.Candidate{}, acceptance.ErrCandidateUnavailable)
			},
			want: func(t *testing.T, r *rig, before snap) {
				t.Helper()
				if got := r.fg.comments.Load(); got != before.comments+1 {
					t.Errorf("comments = %d, want one more than %d", got, before.comments)
				}
			},
		},
		{
			name: "label sync of a passed feature",
			setup: func(r *rig) {
				r.startedRun()
				r.finishRun(allPass())
				if err := r.fg.Forge.RemoveLabel(r.t.Context(), r.repo, r.issue.Number, "lightsout:acceptance-passed"); err != nil {
					r.t.Fatal(err)
				}
			},
			want: func(t *testing.T, r *rig, before snap) {
				t.Helper()
				if got := r.fg.adds.Load(); got != before.adds+1 {
					t.Errorf("label adds = %d, want one more than %d", got, before.adds)
				}
				if got := r.labels(); !slices.Equal(got, []string{"lightsout:acceptance-passed"}) {
					t.Errorf("labels = %v", got)
				}
			},
		},
	}
}

func TestAcceptance_HaltDeniesEveryGuardedWrite(t *testing.T) { // SEC-6, SEC-11
	t.Parallel()
	for _, tc := range slices.Concat(haltCases(), haltPageCases()) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tc.setup(r)
			if !tc.lateHalt {
				r.halt.halted.Store(true)
			}
			before := r.snap()
			_, err := r.fn()
			var re *loop.RetryError
			if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
				t.Fatalf("error = %v, want a deferral wrapping ErrHalted", err)
			}
			after := r.snap()
			if tc.allow != nil {
				tc.allow(&before, after)
			}
			if before != after {
				t.Fatalf("a write was made while halted:\nbefore %+v\nafter  %+v", before, after)
			}
			r.hc.afterGrant = nil
			r.halt.halted.Store(false)
			r.mustReread()
			tc.want(t, r, before)
			// Once: another re-read adds nothing.
			settled := r.snap()
			r.mustReread()
			if again := r.snap(); again.comments != settled.comments || again.pages != settled.pages || again.grants != settled.grants || again.jobs != settled.jobs {
				t.Errorf("the effect happened again: %+v then %+v", settled, again)
			}
		})
	}
}
