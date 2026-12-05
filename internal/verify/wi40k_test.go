// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// syncBuf is a log sink safe for the verifier's goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// memRig is a rig over the in-memory store, with the options applied.
func memRig(t *testing.T, mod ...func(*rigOpts)) *rig {
	t.Helper()
	return newRig(t, func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		st, err := memstore.New(clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}, mod...)
}

// loggingRig is a memRig whose log lines are collected at debug level.
func loggingRig(t *testing.T) (*rig, *syncBuf) {
	t.Helper()
	buf := &syncBuf{}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return memRig(t, func(o *rigOpts) { o.logger = log }), buf
}

// departedOf is the departed list of the repository row.
func (r *rig) departedOf() map[string]int {
	r.t.Helper()
	var row store.Row
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindVerify, string(r.repo)+"/repo")
		return gerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
	var st struct {
		Departed []struct {
			SHA   string `json:"sha"`
			Tries int    `json:"tries"`
		} `json:"departed"`
	}
	if err = jsonUnmarshal(row.Payload, &st); err != nil {
		r.t.Fatal(err)
	}
	out := map[string]int{}
	for _, d := range st.Departed {
		out[d.SHA] = d.Tries
	}
	return out
}

// retryingCandidate queues a pull request, remembers its group in a repository pass, and makes a re-read fail with a
// transient error so the factory writes an in-progress Retrying run on the candidate.
func retryingCandidate(t *testing.T, r *rig) (pr int, cand string, run forge.CheckRun) {
	t.Helper()
	pr, cand = ready(t, r)
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	r.setPolicyError(fmt.Errorf("policy: %w", forge.ErrIncomplete))
	if err := r.reread(pr); err == nil {
		t.Fatal("setup: the re-read did not fail")
	}
	r.setPolicyError(nil)
	run = r.latest(cand)
	if run.ID == "" || run.Status != forge.CheckInProgress || !strings.Contains(run.Output.Summary, "retrying") {
		t.Fatalf("setup: the candidate's run = %+v, want an in-progress Retrying run", run)
	}
	return pr, cand, run
}

func debugOnly(t *testing.T, logs, secret string) {
	t.Helper()
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, secret) && !strings.Contains(line, "level=DEBUG") {
			t.Fatalf("the error text is logged above debug: %s", line)
		}
	}
}

func TestReread_LabelForbiddenStillRecordsVerdict(t *testing.T) { // PIP-2, INTG-1
	t.Parallel()
	r, logs := loggingRig(t)
	pr, cand := ready(t, r)
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	r.flaky.setLabelErrors(fmt.Errorf("add secret-body-xyz: %w", forge.ErrForbidden), nil)
	for range 2 { // the intent, then the publish
		if err := r.reread(pr); err != nil {
			t.Fatalf("the re-read failed on a label refusal: %v", err)
		}
	}
	if r.successes(cand) != 1 {
		t.Fatalf("runs = %+v, want the pass published", r.runs(cand))
	}
	row, ok := r.prRow(pr)
	if !ok {
		t.Fatal("the row was not saved")
	}
	var st struct {
		Label string `json:"label"`
	}
	if err := jsonUnmarshal(row.Payload, &st); err != nil || st.Label != "" {
		t.Fatalf("row label = %q, %v, want it unchanged (empty)", st.Label, err)
	}
	if got := r.labels(pr); len(got) != 0 {
		t.Fatalf("labels = %v, want none written", got)
	}
	if out := logs.String(); !strings.Contains(out, "verify_label_not_written") {
		t.Fatalf("no verify_label_not_written line:\n%s", out)
	}
	debugOnly(t, logs.String(), "secret-body-xyz")

	r.flaky.setLabelErrors(nil, nil)
	if err := r.reread(pr); err != nil {
		t.Fatal(err)
	}
	if got := r.labels(pr); len(got) != 1 {
		t.Fatalf("labels = %v, want one written now", got)
	}
	row, _ = r.prRow(pr)
	if err := jsonUnmarshal(row.Payload, &st); err != nil || st.Label != r.labels(pr)[0] {
		t.Fatalf("row label = %q, %v, want %q", st.Label, err, r.labels(pr)[0])
	}
}

func TestSetLabel_AddsBeforeRemoving(t *testing.T) { // INTG-1
	t.Parallel()
	r := memRig(t)
	r.noGate = true
	pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
	g := r.queue(pr)
	cand := g.Members[0].CandidateSHA
	r.addExecAttempt(cand, "secret-scan", "1", forge.ConclusionNone) // still running
	r.passCI(cand)
	r.ticks(2, pr)
	if l := r.labels(pr); len(l) != 1 || l[0] != "pending" {
		t.Fatalf("setup: labels %v", l)
	}
	if _, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, pr, nil); err != nil {
		t.Fatal(err)
	}
	r.flaky.setLabelErrors(fmt.Errorf("add: %w", forge.ErrForbidden), nil)
	r.ticks(2, pr)
	if l := r.labels(pr); len(l) != 1 || l[0] != "pending" {
		t.Fatalf("labels %v, want the old label kept when the add fails", l)
	}
	if n := r.flaky.labelCallCount("remove"); n != 0 {
		t.Fatalf("RemoveLabel was called %d times before the add succeeded", n)
	}
	r.flaky.setLabelErrors(nil, nil)
	r.ticks(2, pr)
	if l := r.labels(pr); len(l) != 1 || l[0] != "ejected" {
		t.Fatalf("labels %v, want ejected once the add works", l)
	}
}

func TestMergedWork_LabelFailureReturnsError(t *testing.T) { // INTG-1
	t.Parallel()
	r := memRig(t)
	pr, cand := ready(t, r)
	r.ticks(3, pr)
	if r.successes(cand) != 1 {
		t.Fatalf("setup: no pass published: %+v", r.runs(cand))
	}
	m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
	if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
		t.Fatal(err)
	}
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	r.flaky.setLabelErrors(fmt.Errorf("add: %w", forge.ErrForbidden), nil)
	err := r.reread(pr)
	if !errors.Is(err, forge.ErrForbidden) || !strings.Contains(err.Error(), "label merged pull request") {
		t.Fatalf("re-read = %v, want the label failure returned", err)
	}
	r.flaky.setLabelErrors(nil, nil)
	if err = r.reread(pr); err != nil {
		t.Fatal(err)
	}
	if l := r.labels(pr); len(l) != 1 || l[0] != "merged" {
		t.Fatalf("labels %v, want merged", l)
	}
}

// requireNoNewRun fails when the factory wrote a new run or changed an existing one since before was read.
func requireNoNewRun(t *testing.T, before, after []forge.CheckRun) {
	t.Helper()
	if diff := cmp.Diff(before, after); diff != "" {
		t.Fatalf("check runs changed on a permanent refusal (-before +after):\n%s", diff)
	}
}

func TestRetrying_PermanentRefusalWritesNoRetryingCheck(t *testing.T) { // PIP-2, SEC-3
	t.Parallel()
	for _, tc := range []struct {
		name      string
		err       error
		viaPolicy bool // the failing read is the policy source's, not the job executions'
		wantCheck bool
	}{
		{"forbidden", fmt.Errorf("list executions: %w", forge.ErrForbidden), false, false},
		{"invalid", fmt.Errorf("list executions: %w", forge.ErrInvalid), false, false},
		{"unsupported", fmt.Errorf("list executions: %w", forge.ErrUnsupported), false, false},
		{"incomplete", fmt.Errorf("policy: %w", forge.ErrIncomplete), true, true},
		{"not found", fmt.Errorf("list executions: %w", forge.ErrNotFound), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := memRig(t)
			pr, cand := ready(t, r)
			if err := r.repoPass(); err != nil {
				t.Fatal(err)
			}
			if tc.viaPolicy {
				r.setPolicyError(tc.err)
			} else {
				r.flaky.mu.Lock()
				r.flaky.execErr = tc.err
				r.flaky.mu.Unlock()
			}
			before := r.runs(cand)
			if err := r.reread(pr); err == nil {
				t.Fatal("the re-read did not fail")
			}
			got := r.latest(cand)
			wrote := got.ID != "" && got.Status == forge.CheckInProgress
			if wrote != tc.wantCheck {
				t.Fatalf("in-progress run written = %v (%+v), want %v", wrote, got, tc.wantCheck)
			}
			if !tc.wantCheck {
				requireNoNewRun(t, before, r.runs(cand))
			}
			labels := r.labels(pr)
			hasRetrying := len(labels) == 1 && labels[0] == "retrying"
			if !tc.wantCheck && len(labels) != 0 {
				t.Fatalf("labels = %v, want none", labels)
			}
			if tc.wantCheck && tc.name == "not found" && !hasRetrying {
				t.Fatalf("labels = %v, want retrying", labels)
			}
		})
	}
}

func TestRepoPass_DequeuedCandidateRetryingIsCancelled(t *testing.T) { // PIP-2, INTG-1
	t.Parallel()
	r := memRig(t)
	pr, cand, run := retryingCandidate(t, r)
	if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	runs := r.runs(cand)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want the one run, updated in place", runs)
	}
	got := runs[0]
	if got.ID != run.ID || got.Status != forge.CheckCompleted || got.Conclusion != forge.ConclusionCancelled ||
		!strings.Contains(got.Output.Summary, verify.ReasonCandidateLeftQueue) {
		t.Fatalf("run = %+v, want run %s completed cancelled with %s", got, run.ID, verify.ReasonCandidateLeftQueue)
	}
	if r.successes(cand) != 0 {
		t.Fatalf("a success was written on the departed candidate: %+v", runs)
	}
	if diff := cmp.Diff(map[string]int{cand: 1}, r.departedOf()); diff != "" {
		t.Fatalf("departed after the first pass (-want +got):\n%s", diff)
	}
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if d := r.departedOf(); len(d) != 0 {
		t.Fatalf("departed after the second pass = %v, want it settled", d)
	}
	if n := r.flaky.updateCount(); n != 1 {
		t.Fatalf("UpdateCheckRun calls = %d, want 1", n)
	}
}

func TestRepoPass_DepartedCleanupDoesNotShadowLaterPass(t *testing.T) { // SEC-2, PIP-2
	t.Parallel()
	r := memRig(t)
	r.noGate = true
	pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
	g := r.queue(pr)
	cand := g.Members[0].CandidateSHA
	r.addExecAttempt(cand, "secret-scan", "1", forge.ConclusionNone) // still running: a pending run is written
	r.passCI(cand)
	r.ticks(2, pr)
	pending := r.latest(cand)
	if pending.Status != forge.CheckInProgress {
		t.Fatalf("setup: latest = %+v, want an in-progress pending run", pending)
	}
	if err := r.fg.Dequeue(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	var success forge.CheckRun
	r.flaky.mu.Lock()
	r.flaky.beforeUpdate = func() {
		// A publish that raced the cleanup: written after the list, before the update.
		run, err := r.fg.CreateCheckRun(t.Context(), r.repo, forge.CheckRunInput{
			HeadSHA: cand, Name: verify.CheckName, Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess,
			Output: verify.Render(verify.Verdict{Disposition: verify.Pass}),
		})
		if err != nil {
			t.Error(err)
		}
		success = run
	}
	r.flaky.mu.Unlock()
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	runs := r.runs(cand)
	if len(runs) != 2 || runs[0].ID != pending.ID || runs[0].Conclusion != forge.ConclusionCancelled {
		t.Fatalf("runs = %+v, want the pending run cancelled in place and the success after it", runs)
	}
	if latest := r.latest(cand); latest.ID != success.ID || latest.Conclusion != forge.ConclusionSuccess {
		t.Fatalf("latest = %+v, want the later success to stay the latest run", latest)
	}
	// A merge of the candidate still finds the success: the cleanup did not shadow it.
	m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
	if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
		t.Fatal(err)
	}
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if len(r.rec.merges) != 1 || !r.rec.merges[0].HadPass || r.auditCount("merge-without-verdict") != 0 {
		t.Fatalf("merges = %+v, breaches = %d, want a merge with its pass and no breach", r.rec.merges, r.auditCount("merge-without-verdict"))
	}
}

func TestRepoPass_DepartedSurvivesUnreadableMerges(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	pr, cand, run := retryingCandidate(t, r)
	if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	r.flaky.mu.Lock()
	r.flaky.mergesErr = fmt.Errorf("merges: %w", forge.ErrIncomplete)
	r.flaky.mu.Unlock()
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if got := r.latest(cand); got.ID != run.ID || got.Conclusion != forge.ConclusionCancelled {
		t.Fatalf("run = %+v, want it completed while only the merges were unreadable", got)
	}
	if diff := cmp.Diff(map[string]int{cand: 1}, r.departedOf()); diff != "" {
		t.Fatalf("departed (-want +got):\n%s", diff)
	}
	// With the groups unreadable nothing is written and the list is kept as it was.
	r.flaky.mu.Lock()
	r.flaky.mergesErr = nil
	r.flaky.groupsErr = fmt.Errorf("groups: %w", forge.ErrIncomplete)
	r.flaky.mu.Unlock()
	updates := r.flaky.updateCount()
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if n := r.flaky.updateCount(); n != updates {
		t.Fatalf("UpdateCheckRun calls = %d, want %d: nothing is written while the groups are unreadable", n, updates)
	}
	if diff := cmp.Diff(map[string]int{cand: 1}, r.departedOf()); diff != "" {
		t.Fatalf("departed after an unreadable pass (-want +got):\n%s", diff)
	}
	r.flaky.mu.Lock()
	r.flaky.groupsErr = nil
	r.flaky.mu.Unlock()
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if d := r.departedOf(); len(d) != 0 {
		t.Fatalf("departed = %v, want it settled once the groups are readable", d)
	}
}

func TestRepoPass_DepartedRetriedAfterTransientFailure(t *testing.T) { // PIP-2
	t.Parallel()
	r, logs := loggingRig(t)
	pr, cand, run := retryingCandidate(t, r)
	if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	r.flaky.mu.Lock()
	r.flaky.updateErrs = []error{fmt.Errorf("update secret-detail-abc: %w", forge.ErrIncomplete)}
	r.flaky.mu.Unlock()
	if err := r.repoPass(); err != nil {
		t.Fatalf("the pass failed on the cleanup: %v", err)
	}
	if got := r.latest(cand); got.ID != run.ID || got.Status != forge.CheckInProgress {
		t.Fatalf("run = %+v, want it still in progress", got)
	}
	if diff := cmp.Diff(map[string]int{cand: 1}, r.departedOf()); diff != "" {
		t.Fatalf("the pass did not commit its row with the entry (-want +got):\n%s", diff)
	}
	if !strings.Contains(logs.String(), "verify_departed_check_not_settled") {
		t.Fatalf("no warning logged:\n%s", logs.String())
	}
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, "secret-detail-abc") {
			t.Fatalf("the error text is logged: %s", line)
		}
	}
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if got := r.latest(cand); got.ID != run.ID || got.Conclusion != forge.ConclusionCancelled {
		t.Fatalf("run = %+v, want it cancelled on the next pass", got)
	}
}

func TestRepoPass_DepartedCompletedFailureLeftAlone(t *testing.T) { // SEC-11, PIP-2
	t.Parallel()
	r := memRig(t)
	pr, cand, _ := retryingCandidate(t, r)
	if _, err := r.fg.CreateCheckRun(t.Context(), r.repo, forge.CheckRunInput{
		HeadSHA: cand, Name: verify.CheckName, Status: forge.CheckCompleted, Conclusion: forge.ConclusionFailure,
	}); err != nil {
		t.Fatal(err)
	}
	before := r.runs(cand)
	if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(before, r.runs(cand)); diff != "" {
		t.Fatalf("runs changed (-before +after):\n%s", diff)
	}
	if n := r.flaky.updateCount(); n != 0 {
		t.Fatalf("UpdateCheckRun calls = %d, want 0", n)
	}
}

func TestRepoPass_DepartedForeignRunLeftAlone(t *testing.T) { // SEC-11, PIP-2
	t.Parallel()
	r := memRig(t)
	pr, cand := ready(t, r)
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	foreign, err := r.fg.AddCheckRun(t.Context(), forge.CheckRun{
		Repo: r.repo, HeadSHA: cand, Name: verify.CheckName, ProducerAppID: "666", Status: forge.CheckInProgress, Started: r.clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
		t.Fatal(err)
	}
	if err = r.repoPass(); err != nil {
		t.Fatal(err)
	}
	runs, err := r.fg.ListCheckRuns(t.Context(), r.repo, cand)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, run := range runs {
		if run.Name == verify.CheckName && (run.ID != foreign.ID || run.Status != forge.CheckInProgress) {
			t.Fatalf("run = %+v, want only the foreign run, untouched", run)
		}
		found = found || run.ID == foreign.ID
	}
	if !found {
		t.Fatalf("runs = %+v, want the foreign run", runs)
	}
	if n := r.flaky.updateCount(); n != 0 {
		t.Fatalf("UpdateCheckRun calls = %d, want 0", n)
	}
}

func TestRepoPass_DepartedLiveCandidateUntouched(t *testing.T) { // SEC-11, PIP-2
	t.Parallel()
	r := memRig(t)
	pr, cand, run := retryingCandidate(t, r)
	if err := r.repoPass(); err != nil { // the pull request is still in its group
		t.Fatal(err)
	}
	if got := r.latest(cand); got.ID != run.ID || got.Status != forge.CheckInProgress {
		t.Fatalf("run = %+v, want it untouched while %d is queued", got, pr)
	}
	if n := r.flaky.updateCount(); n != 0 {
		t.Fatalf("UpdateCheckRun calls = %d, want 0", n)
	}
}

func TestRepoPass_DepartedForbiddenIsDroppedAfterFiveTries(t *testing.T) { // SEC-11, PIP-2
	t.Parallel()
	for _, tc := range []string{"list", "update"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			r, logs := loggingRig(t)
			pr, cand, _ := retryingCandidate(t, r)
			if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
				t.Fatal(err)
			}
			forbidden := fmt.Errorf("%s: %w", tc, forge.ErrForbidden)
			r.flaky.mu.Lock()
			if tc == "list" {
				r.flaky.listRunsErr = forbidden
			} else {
				r.flaky.updateErr = forbidden
			}
			r.flaky.mu.Unlock()
			for i := 1; i <= 5; i++ {
				if err := r.repoPass(); err != nil {
					t.Fatalf("pass %d failed on the cleanup: %v", i, err)
				}
				if diff := cmp.Diff(map[string]int{cand: i}, r.departedOf()); diff != "" {
					t.Fatalf("departed after pass %d (-want +got):\n%s", i, diff)
				}
			}
			if err := r.repoPass(); err != nil {
				t.Fatal(err)
			}
			if d := r.departedOf(); len(d) != 0 {
				t.Fatalf("departed = %v, want it dropped", d)
			}
			out := logs.String()
			if !strings.Contains(out, "verify_departed_check_not_settled") || !strings.Contains(out, "verify_departed_dropped") {
				t.Fatalf("missing warnings:\n%s", out)
			}
		})
	}
}

func TestSetLabel_RemoveFailureStillRecordsVerdict(t *testing.T) { // PIP-2, INTG-1
	t.Parallel()
	r := memRig(t)
	r.noGate = true
	pr := r.addPR(r.alice, map[string]string{"svc/b/new.go": "package b\n"}, false)
	g := r.queue(pr)
	cand := g.Members[0].CandidateSHA
	r.addExecAttempt(cand, "secret-scan", "1", forge.ConclusionNone) // still running
	r.passCI(cand)
	r.ticks(2, pr)
	if _, err := r.fg.EjectMember(t.Context(), r.repo, g.CandidateSHA, pr, nil); err != nil {
		t.Fatal(err)
	}
	r.flaky.setLabelErrors(nil, fmt.Errorf("remove: %w", forge.ErrForbidden))
	r.ticks(2, pr)
	if got := r.candidateState(pr, cand); got != "ejected" {
		t.Fatalf("candidate state = %q, want the verdict recorded", got)
	}
	if l := r.labels(pr); !slices.Contains(l, "ejected") {
		t.Fatalf("labels = %v, want the new label added before the failed removal", l)
	}
}

func TestRetrying_CandidateLeftAfterGroupReadIsCancelled(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	pr, cand := ready(t, r)
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	// The pull request leaves the queue after the re-read chose the candidate, just before the Retrying check is
	// created: the race the writer-side recheck covers.
	r.flaky.setAfterCreate(func(forge.CheckRunInput) {
		if err := r.fg.ClosePullRequest(t.Context(), r.repo, pr); err != nil {
			t.Error(err)
		}
	})
	r.setPolicyError(fmt.Errorf("policy: %w", forge.ErrIncomplete))
	if err := r.reread(pr); err == nil {
		t.Fatal("the re-read did not fail")
	}
	r.setPolicyError(nil)
	runs := r.runs(cand)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want the one run", runs)
	}
	got := runs[0]
	if got.Status != forge.CheckCompleted || got.Conclusion != forge.ConclusionCancelled ||
		!strings.Contains(got.Output.Summary, verify.ReasonCandidateLeftQueue) {
		t.Fatalf("run = %+v, want completed cancelled with %s", got, verify.ReasonCandidateLeftQueue)
	}
	if r.successes(cand) != 0 {
		t.Fatalf("a success was written on the departed candidate: %+v", runs)
	}
}

func TestRetrying_CandidateStillQueuedKeepsRetrying(t *testing.T) { // PIP-2
	t.Parallel()
	r := memRig(t)
	_, cand, run := retryingCandidate(t, r)
	got := r.latest(cand)
	if got.ID != run.ID || got.Status != forge.CheckInProgress || got.Conclusion != forge.ConclusionNone {
		t.Fatalf("run = %+v, want the Retrying run still in progress", got)
	}
	if n := r.flaky.updateCount(); n != 0 {
		t.Fatalf("UpdateCheckRun calls = %d, want none for a candidate that is still queued", n)
	}
}
