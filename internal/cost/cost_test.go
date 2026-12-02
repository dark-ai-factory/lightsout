// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package cost_test

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/cost/costtest"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/quota"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/runrecord/ledgertest"
	"github.com/elliott-davis/lightsout/internal/runrecord/memrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

var update = flag.Bool("update", false, "rewrite testdata/record_ids.golden")

var now0 = time.Date(2026, time.November, 10, 12, 0, 0, 123456789, time.UTC)

// period0 is the UTC month of now0.
const period0 = "2026-11"

type rig struct {
	t     *testing.T
	m     *cost.Meter
	l     runrecord.Ledger
	src   *costtest.Source
	clock *costtest.Clock
	logs  *bytes.Buffer
}

func newRig(t *testing.T, l runrecord.Ledger, cfg *install.Config) *rig {
	t.Helper()
	r := &rig{t: t, l: l, src: costtest.NewSource(cfg), clock: costtest.NewClock(now0), logs: &bytes.Buffer{}}
	m, err := cost.New(cost.Config{
		Ledger: l, Install: r.src, Clock: r.clock.Now,
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}})),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.m = m
	return r
}

// eachLedger runs fn over the in-memory ledger and, with LIGHTSOUT_TEST_POSTGRES_URL set, the PostgreSQL one.
func eachLedger(t *testing.T, fn func(t *testing.T, r *rig)) {
	t.Helper()
	t.Run("mem", func(t *testing.T) {
		t.Parallel()
		fn(t, newRig(t, memrecord.New(), costtest.Install(t, false)))
	})
	t.Run("pg", func(t *testing.T) {
		costtest.PGBase(t)
		st := costtest.OpenPG(t, time.Now)
		fn(t, newRig(t, st.RunRecords(), costtest.Install(t, false)))
	})
}

func (r *rig) sum(f runrecord.Filter) runrecord.Totals {
	r.t.Helper()
	got, err := r.m.Sum(r.t.Context(), f)
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

func TestRecordSession_AttributesToFeatureIncludingFailed(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		listed := cost.Attribution{Repo: costtest.Listed, Feature: "I_f1", Change: "c1", PlanRevision: "pr1", Role: "coder"}
		unlisted := cost.Attribution{Repo: "777", Feature: "I_f1", Change: "c2", PlanRevision: "pr1", Role: "coder"}
		a, err := r.m.RecordSession(ctx, listed, cost.SessionEnd{RequestID: "req-1", Outcome: runrecord.OutcomeSucceeded, Tokens: 1200, GPUSeconds: 40})
		if err != nil || a.New != 1 || !slices.Equal(a.Charges, []cost.Charge{{Team: costtest.Team, Period: period0}}) {
			t.Fatalf("listed: %+v, %v", a, err)
		}
		b, err := r.m.RecordSession(ctx, unlisted, cost.SessionEnd{RequestID: "req-2", Outcome: runrecord.OutcomeFailed, Tokens: 300, GPUSeconds: 7})
		wantTeam := string(quota.ChargeFor(costtest.Install(t, false).Quotas(), "777").Team)
		if err != nil || b.New != 1 || !slices.Equal(b.Charges, []cost.Charge{{Team: wantTeam, Period: period0}}) || !strings.HasPrefix(wantTeam, "_repo:") {
			t.Fatalf("unlisted: %+v, %v (want team %s)", b, err, wantTeam)
		}
		got, err := r.m.Feature(ctx, "I_f1")
		if err != nil {
			t.Fatal(err)
		}
		want := runrecord.Totals{
			All: runrecord.Usage{Tokens: 1500, GPUSeconds: 47}, Failed: runrecord.Usage{Tokens: 300, GPUSeconds: 7}, Records: 2,
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("feature totals (-want +got):\n%s", diff)
		}
		if got := r.sum(runrecord.Filter{Team: costtest.Team}); got.Records != 1 || got.All.Tokens != 1200 {
			t.Errorf("listed team totals = %+v", got)
		}
		if got := r.sum(runrecord.Filter{Team: wantTeam}); got.Records != 1 || got.Failed.Tokens != 300 {
			t.Errorf("repo team totals = %+v", got)
		}
	})
}

func TestRecordSession_ReplayedReportNotDoubleCounted(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		a := cost.Attribution{Repo: costtest.Listed, Feature: "I_f1", Role: "coder"}
		end := cost.SessionEnd{RequestID: "req-9", Outcome: runrecord.OutcomeSucceeded, Tokens: 500, GPUSeconds: 5}
		if got, err := r.m.RecordSession(ctx, a, end); err != nil || got.New != 1 {
			t.Fatalf("first: %+v, %v", got, err)
		}
		if got, err := r.m.RecordSession(ctx, a, end); err != nil || got.Repeats != 1 || got.New != 0 {
			t.Fatalf("replay: %+v, %v", got, err)
		}
		for name, e := range map[string]cost.SessionEnd{
			"usage":   {RequestID: "req-9", Outcome: runrecord.OutcomeSucceeded, Tokens: 501, GPUSeconds: 5},
			"outcome": {RequestID: "req-9", Outcome: runrecord.OutcomeFailed, Tokens: 500, GPUSeconds: 5},
		} {
			if _, err := r.m.RecordSession(ctx, a, e); !errors.Is(err, runrecord.ErrConflict) {
				t.Errorf("%s: err = %v, want ErrConflict", name, err)
			}
		}
		if got := r.sum(runrecord.Filter{}); got.Records != 1 || got.All.Tokens != 500 {
			t.Errorf("totals = %+v, want the first report once", got)
		}
	})
}

func TestRecordSession_IdempotentAcrossTeamReassignment(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		r.src.Set(costtest.InstallRepos(t, false, nil)) // 111 is not listed yet
		repoTeam := string(quota.ChargeFor(costtest.InstallRepos(t, false, nil).Quotas(), costtest.Listed).Team)
		a := cost.Attribution{Repo: costtest.Listed, Feature: "I_f1"}
		end := cost.SessionEnd{RequestID: "req-moved", Outcome: runrecord.OutcomeSucceeded, Tokens: 70, GPUSeconds: 3}
		first, err := r.m.RecordSession(ctx, a, end)
		if err != nil || !slices.Equal(first.Charges, []cost.Charge{{Team: repoTeam, Period: period0}}) {
			t.Fatalf("first: %+v, %v", first, err)
		}
		r.src.Set(costtest.Install(t, false)) // the repo moves to the listed team
		again, err := r.m.RecordSession(ctx, a, end)
		if err != nil || again.Repeats != 1 || again.New != 0 {
			t.Fatalf("replay after reassignment: %+v, %v", again, err)
		}
		if !slices.Equal(again.Charges, []cost.Charge{{Team: repoTeam, Period: period0}}) {
			t.Errorf("Recorded.Charges = %v, want the original team %q", again.Charges, repoTeam)
		}
		if got := r.sum(runrecord.Filter{Team: repoTeam}); got.Records != 1 {
			t.Errorf("original team records = %d, want 1", got.Records)
		}
		if got := r.sum(runrecord.Filter{Team: costtest.Team}); got.Records != 0 {
			t.Errorf("new team records = %d, want 0", got.Records)
		}
		if !strings.Contains(r.logs.String(), "cost_attribution_kept") {
			t.Error("a kept attribution was not logged")
		}
	})
}

func job(run, attempt, id string, c forge.CheckConclusion, secs int) forge.JobExecution {
	start := now0.Add(-time.Hour)
	return forge.JobExecution{
		Repo: costtest.Listed, RunID: run, RunAttempt: attempt, JobID: id, Conclusion: c,
		Started: start, Completed: start.Add(time.Duration(secs) * time.Second),
	}
}

// The anomalous job is j13 / run11 (35*86400+1 s); none of its values may reach the log. The leak list is
// derived from that fixture, in every rendering a log call could plausibly use.
func TestRecordCIJobs_EveryAttemptCounted(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		a := cost.Attribution{Repo: costtest.Listed, Feature: "I_f1", Change: "c1", PlanRevision: "pr1"}
		anomalous := job("run11", "1", "j13", forge.ConclusionSuccess, 35*86400+1)
		jobs := []forge.JobExecution{
			job("run1", "1", "j1", forge.ConclusionFailure, 61),   // 2 minutes' worth: 61 s
			job("run1", "2", "j2", forge.ConclusionSuccess, 30),   // attempt 2
			job("run2", "1", "j3", forge.ConclusionNeutral, 5),    // neutral succeeded
			job("run3", "1", "j4", forge.ConclusionCancelled, 7),  // failed
			job("run4", "1", "j5", forge.ConclusionTimedOut, 11),  // failed
			job("run5", "", "j6", forge.ConclusionSuccess, 13),    // no attempt: recorded by job ID
			job("run6", "1", "j7", forge.ConclusionSkipped, 1),    // skipped
			job("run7", "1", "j8", forge.ConclusionNone, 1),       // no conclusion
			job("run8", "1", "", forge.ConclusionSuccess, 1),      // no job ID
			job("", "1", "j10", forge.ConclusionSuccess, 1),       // no run ID
			job("run9", "1", "j11", forge.CheckConclusion(99), 1), // unknown conclusion
			job("run10", "1", "j12", forge.ConclusionSuccess, 0),  // zero seconds: recorded as zero
			anomalous,
		}
		foreign := job("run12", "1", "j14", forge.ConclusionSuccess, 9)
		foreign.Repo = "999"
		zeroTime := job("run13", "1", "j15", forge.ConclusionSuccess, 9)
		zeroTime.Started = time.Time{}
		backwards := job("run14", "1", "j16", forge.ConclusionSuccess, 9)
		backwards.Completed = backwards.Started.Add(-time.Second)
		subsecond := job("run15", "1", "j17", forge.ConclusionSuccess, 0)
		subsecond.Completed = subsecond.Started.Add(1500 * time.Millisecond) // ceil: 2 s
		jobs = append(jobs, foreign, zeroTime, backwards, subsecond)
		got, err := r.m.RecordCIJobs(ctx, a, jobs)
		if err != nil {
			t.Fatal(err)
		}
		want := cost.Recorded{New: 8, Skipped: 8, Anomalous: 1, Charges: []cost.Charge{{Team: costtest.Team, Period: period0}}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("Recorded (-want +got):\n%s", diff)
		}
		tot := r.sum(runrecord.Filter{Feature: "I_f1"})
		wantTot := runrecord.Totals{
			All:     runrecord.Usage{CISeconds: 61 + 30 + 5 + 7 + 11 + 13 + 0 + 2},
			Failed:  runrecord.Usage{CISeconds: 61 + 7 + 11},
			Records: 8,
		}
		if diff := cmp.Diff(wantTot, tot); diff != "" {
			t.Errorf("totals (-want +got):\n%s", diff)
		}
		logs := r.logs.String()
		var anomalies []string
		for _, line := range strings.Split(logs, "\n") {
			if strings.Contains(line, "msg=cost_ci_job_anomalous") {
				anomalies = append(anomalies, line)
			}
		}
		if len(anomalies) != 1 || anomalies[0] != "level=WARN msg=cost_ci_job_anomalous" {
			t.Errorf("anomaly log lines = %q, want exactly [level=WARN msg=cost_ci_job_anomalous]; log:\n%s", anomalies, logs)
		}
		// No line in the log, not only the anomaly line, may carry the anomalous job's values (SEC-1).
		d := anomalous.Completed.Sub(anomalous.Started)
		leaks := []string{
			anomalous.JobID, anomalous.RunID,
			strconv.Itoa(35*86400 + 1), d.String(),
			strconv.FormatFloat(d.Seconds(), 'g', -1, 64), strconv.FormatFloat(d.Hours(), 'g', -1, 64),
			anomalous.Started.Format(time.RFC3339), anomalous.Completed.Format(time.RFC3339),
			anomalous.Started.Format(time.RFC3339Nano), anomalous.Completed.Format(time.RFC3339Nano),
			strconv.FormatInt(anomalous.Started.Unix(), 10), strconv.FormatInt(anomalous.Completed.Unix(), 10),
			"2026-11-", "2026-12-",
		}
		for _, leak := range leaks {
			if strings.Contains(logs, leak) {
				t.Errorf("the log carries %q; log:\n%s", leak, logs)
			}
		}
		// A replay is a repeat.
		again, err := r.m.RecordCIJobs(ctx, a, jobs[:2])
		if err != nil || again.Repeats != 2 || again.New != 0 {
			t.Errorf("replay: %+v, %v", again, err)
		}
	})
}

func TestRecordCIJobs_MergeGroupJobRecordedOnceForTwoFeatures(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		j := []forge.JobExecution{job("mg1", "1", "jmg", forge.ConclusionSuccess, 40)}
		first := cost.Attribution{Repo: costtest.Listed, Feature: "I_a", Change: "ca"}
		second := cost.Attribution{Repo: costtest.Listed, Feature: "I_b", Change: "cb"}
		if got, err := r.m.RecordCIJobs(ctx, first, j); err != nil || got.New != 1 {
			t.Fatalf("first: %+v, %v", got, err)
		}
		if got, err := r.m.RecordCIJobs(ctx, second, j); err != nil || got.Repeats != 1 || got.New != 0 {
			t.Fatalf("second: %+v, %v", got, err)
		}
		if got := r.sum(runrecord.Filter{Feature: "I_a"}); got.Records != 1 {
			t.Errorf("first feature records = %d, want 1", got.Records)
		}
		if got := r.sum(runrecord.Filter{Feature: "I_b"}); got.Records != 0 {
			t.Errorf("second feature records = %d, want 0", got.Records)
		}
	})
}

func TestRecordSession_RejectsInvalid(t *testing.T) { // COST-5
	r := newRig(t, memrecord.New(), costtest.Install(t, false))
	ok := cost.SessionEnd{RequestID: "req-1", Outcome: runrecord.OutcomeSucceeded, Tokens: 10, GPUSeconds: 1}
	a := cost.Attribution{Repo: costtest.Listed, Feature: "I_f1"}
	cases := map[string]func(*cost.SessionEnd, *cost.Attribution){
		"negative tokens":   func(e *cost.SessionEnd, _ *cost.Attribution) { e.Tokens = -1 },
		"oversized tokens":  func(e *cost.SessionEnd, _ *cost.Attribution) { e.Tokens = runrecord.MaxTokens + 1 },
		"negative gpu":      func(e *cost.SessionEnd, _ *cost.Attribution) { e.GPUSeconds = -1 },
		"oversized gpu":     func(e *cost.SessionEnd, _ *cost.Attribution) { e.GPUSeconds = runrecord.MaxGPUSeconds + 1 },
		"empty request ID":  func(e *cost.SessionEnd, _ *cost.Attribution) { e.RequestID = "" },
		"request ID space":  func(e *cost.SessionEnd, _ *cost.Attribution) { e.RequestID = "a b" },
		"long request ID":   func(e *cost.SessionEnd, _ *cost.Attribution) { e.RequestID = strings.Repeat("a", 129) },
		"unknown outcome":   func(e *cost.SessionEnd, _ *cost.Attribution) { e.Outcome = "maybe" },
		"no feature/train":  func(_ *cost.SessionEnd, a *cost.Attribution) { a.Feature = "" },
		"change no feature": func(_ *cost.SessionEnd, a *cost.Attribution) { a.Feature, a.Change, a.Train = "", "c1", "t1" },
		"bad role":          func(_ *cost.SessionEnd, a *cost.Attribution) { a.Role = "Coder!" },
		"empty repo":        func(_ *cost.SessionEnd, a *cost.Attribution) { a.Repo = "" },
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			e, at := ok, a
			mod(&e, &at)
			if _, err := r.m.RecordSession(t.Context(), at, e); !errors.Is(err, runrecord.ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
	if got := r.sum(runrecord.Filter{}); got.Records != 0 {
		t.Errorf("an invalid session was stored: %+v", got)
	}
}

func TestRecordID_Golden(t *testing.T) { // COST-5
	t.Parallel()
	var b strings.Builder
	fmt.Fprintf(&b, "session req-1 %s\n", cost.SessionRecordID("req-1"))
	fmt.Fprintf(&b, "session req-2 %s\n", cost.SessionRecordID("req-2"))
	fmt.Fprintf(&b, "ci-job 111 run1 job1 %s\n", cost.CIJobRecordID("111", "run1", "job1"))
	fmt.Fprintf(&b, "ci-job 11 1run1 job1 %s\n", cost.CIJobRecordID("11", "1run1", "job1"))
	fmt.Fprintf(&b, "ci-job 111 run1 job2 %s\n", cost.CIJobRecordID("111", "run1", "job2"))
	const path = "testdata/record_ids.golden"
	if *update {
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(string(want), b.String()); diff != "" {
		t.Errorf("record IDs changed (-golden +got); regenerate with -update only if the change is intended:\n%s", diff)
	}
	if cost.CIJobRecordID("111", "run1", "job1") == cost.CIJobRecordID("11", "1run1", "job1") {
		t.Error("field boundaries shifted an ID")
	}
}

func TestTrainTotals_Reconcile(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		inTrain := cost.Attribution{Repo: costtest.Listed, Feature: "I_a", Change: "ca", Train: "train-1"}
		untagged := cost.Attribution{Repo: costtest.Listed, Feature: "I_a", Change: "ca"}
		other := cost.Attribution{Repo: "777", Feature: "I_b", Change: "cb", Train: "train-2"}
		trainOnly := cost.Attribution{Repo: costtest.Listed, Train: "train-1"} // the Union CI of the train: no feature
		if _, err := r.m.RecordCIJobs(ctx, trainOnly, []forge.JobExecution{job("u1", "1", "union", forge.ConclusionFailure, 120)}); err != nil {
			t.Fatal(err)
		}
		steps := []struct {
			a   cost.Attribution
			end cost.SessionEnd
		}{
			{inTrain, cost.SessionEnd{RequestID: "s1", Outcome: runrecord.OutcomeSucceeded, Tokens: 100, GPUSeconds: 1}},
			{untagged, cost.SessionEnd{RequestID: "s2", Outcome: runrecord.OutcomeFailed, Tokens: 200, GPUSeconds: 2}},
			{other, cost.SessionEnd{RequestID: "s3", Outcome: runrecord.OutcomeSucceeded, Tokens: 400, GPUSeconds: 4}},
		}
		for _, s := range steps {
			if _, err := r.m.RecordSession(ctx, s.a, s.end); err != nil {
				t.Fatal(err)
			}
		}
		checkReconciles(t, r)
		train, err := r.m.Train(ctx, "train-1")
		if err != nil {
			t.Fatal(err)
		}
		// The train's own CI (120 s, failed) and the one tagged session; the untagged session is not in it.
		want := runrecord.Totals{All: runrecord.Usage{Tokens: 100, GPUSeconds: 1, CISeconds: 120}, Failed: runrecord.Usage{CISeconds: 120}, Records: 2}
		if diff := cmp.Diff(want, train); diff != "" {
			t.Errorf("train-1 (-want +got):\n%s", diff)
		}
		byFeature, err := r.m.SumBy(ctx, runrecord.Filter{}, runrecord.DimFeature)
		if err != nil {
			t.Fatal(err)
		}
		if got := byFeature[""]; got.Records != 1 || got.All.CISeconds != 120 {
			t.Errorf("featureless group = %+v", got)
		}
	})
}

func TestOver(t *testing.T) { // COST-1
	t.Parallel()
	for name, tc := range map[string]struct {
		est    specplan.Estimate
		actual runrecord.Usage
		want   []cost.Dimension
	}{
		"within":                {specplan.Estimate{Tokens: 100, GPUSeconds: 10, CIMinutes: 2}, runrecord.Usage{Tokens: 100, GPUSeconds: 10, CISeconds: 120}, nil},
		"tokens":                {specplan.Estimate{Tokens: 100, GPUSeconds: 10, CIMinutes: 2}, runrecord.Usage{Tokens: 101}, []cost.Dimension{cost.DimTokens}},
		"ci one second over":    {specplan.Estimate{Tokens: 1, GPUSeconds: 1, CIMinutes: 2}, runrecord.Usage{CISeconds: 121}, []cost.Dimension{cost.DimCIMinutes}},
		"all":                   {specplan.Estimate{Tokens: 1, GPUSeconds: 1, CIMinutes: 1}, runrecord.Usage{Tokens: 2, GPUSeconds: 2, CISeconds: 61}, []cost.Dimension{cost.DimTokens, cost.DimGPUSeconds, cost.DimCIMinutes}},
		"zero estimate is real": {specplan.Estimate{}, runrecord.Usage{Tokens: 1}, []cost.Dimension{cost.DimTokens}},
		"zero estimate unused":  {specplan.Estimate{}, runrecord.Usage{}, nil},
		"huge ci minutes":       {specplan.Estimate{Tokens: 1, GPUSeconds: 1, CIMinutes: math.MaxInt64}, runrecord.Usage{CISeconds: math.MaxInt64}, nil},
		"ci overflow edge":      {specplan.Estimate{Tokens: 1, GPUSeconds: 1, CIMinutes: math.MaxInt64/60 + 1}, runrecord.Usage{CISeconds: math.MaxInt64}, nil},
	} {
		if diff := cmp.Diff(tc.want, cost.Over(tc.est, tc.actual)); diff != "" {
			t.Errorf("%s (-want +got):\n%s", name, diff)
		}
	}
}

func TestNew_RejectsNil(t *testing.T) {
	t.Parallel()
	good := cost.Config{Ledger: memrecord.New(), Install: costtest.NewSource(nil), Clock: time.Now, Logger: slog.New(slog.DiscardHandler)}
	for name, mod := range map[string]func(*cost.Config){
		"ledger": func(c *cost.Config) { c.Ledger = nil }, "install": func(c *cost.Config) { c.Install = nil },
		"clock": func(c *cost.Config) { c.Clock = nil }, "logger": func(c *cost.Config) { c.Logger = nil },
	} {
		c := good
		mod(&c)
		if _, err := cost.New(c); err == nil {
			t.Errorf("%s: New accepted nil", name)
		}
	}
	if _, err := cost.New(good); err != nil {
		t.Error(err)
	}
}

// checkReconciles requires SumBy over each dimension to add up to Sum, for a few filters.
func checkReconciles(t *testing.T, r *rig) {
	t.Helper()
	ctx := t.Context()
	for _, f := range []*runrecord.Filter{{}, {Team: costtest.Team}, {Feature: "I_a"}} {
		want, err := r.m.Sum(ctx, *f)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range []runrecord.Dim{runrecord.DimFeature, runrecord.DimTeam, runrecord.DimTrain} {
			groups, err := r.m.SumBy(ctx, *f, d)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, ledgertest.SumOf(t, groups)); diff != "" {
				t.Errorf("filter %+v dim %s (-Sum +SumBy):\n%s", *f, d, diff)
			}
		}
	}
}

func TestRecordCIJobs_ChargesListEveryTeamTouched(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		r.src.Set(costtest.InstallRepos(t, false, nil)) // 111 is not listed yet
		teamA := string(quota.ChargeFor(costtest.InstallRepos(t, false, nil).Quotas(), costtest.Listed).Team)
		a := cost.Attribution{Repo: costtest.Listed, Feature: "I_f1"}
		old := job("run1", "1", "j1", forge.ConclusionSuccess, 10)
		if got, err := r.m.RecordCIJobs(ctx, a, []forge.JobExecution{old}); err != nil || !slices.Equal(got.Charges, []cost.Charge{{Team: teamA, Period: period0}}) {
			t.Fatalf("first: %+v, %v", got, err)
		}
		r.src.Set(costtest.Install(t, false)) // the repo moves to the listed team
		got, err := r.m.RecordCIJobs(ctx, a, []forge.JobExecution{old, job("run2", "1", "j2", forge.ConclusionSuccess, 10)})
		if err != nil {
			t.Fatal(err)
		}
		want := []cost.Charge{{Team: teamA, Period: period0}, {Team: costtest.Team, Period: period0}}
		slices.SortFunc(want, func(a, b cost.Charge) int { return strings.Compare(a.Team, b.Team) })
		if got.New != 1 || got.Repeats != 1 || !slices.Equal(got.Charges, want) {
			t.Errorf("batch = %+v, want one new, one repeat and charges %v", got, want)
		}
	})
}

func TestMeter_EmptyKeyIsInvalid(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		if _, err := r.m.RecordSession(ctx, cost.Attribution{Repo: costtest.Listed, Feature: "I_f1"},
			cost.SessionEnd{RequestID: "req-1", Outcome: runrecord.OutcomeSucceeded, Tokens: 5}); err != nil {
			t.Fatal(err)
		}
		for name, call := range map[string]func() error{
			"feature": func() error { _, err := r.m.Feature(ctx, ""); return err },
			"team":    func() error { _, err := r.m.Team(ctx, "", time.Time{}, time.Time{}); return err },
			"train":   func() error { _, err := r.m.Train(ctx, ""); return err },
		} {
			if err := call(); !errors.Is(err, runrecord.ErrInvalid) {
				t.Errorf("%s: err = %v, want runrecord.ErrInvalid", name, err)
			}
		}
	})
}

func TestOverBudget(t *testing.T) { // COST-1
	t.Parallel()
	i64 := func(v int64) *int64 { return &v }
	huge := runrecord.Usage{Tokens: math.MaxInt64, GPUSeconds: math.MaxInt64, CISeconds: math.MaxInt64}
	for _, tc := range []struct {
		name   string
		budget install.Budget
		actual runrecord.Usage
		want   []cost.Dimension
	}{
		{"gpu over", install.Budget{GPUSeconds: i64(10)}, runrecord.Usage{GPUSeconds: 11}, []cost.Dimension{cost.DimGPUSeconds}},
		{"gpu equal", install.Budget{GPUSeconds: i64(10)}, runrecord.Usage{GPUSeconds: 10}, nil},
		{"ci over", install.Budget{CIMinutes: i64(2)}, runrecord.Usage{CISeconds: 121}, []cost.Dimension{cost.DimCIMinutes}},
		{"ci equal", install.Budget{CIMinutes: i64(2)}, runrecord.Usage{CISeconds: 120}, nil},
		{"all unset", install.Budget{}, huge, nil},
		{
			"mix",
			install.Budget{Tokens: i64(5), CIMinutes: i64(1)},
			runrecord.Usage{Tokens: 6, GPUSeconds: 1e9, CISeconds: 61},
			[]cost.Dimension{cost.DimTokens, cost.DimCIMinutes},
		},
		{"mix of one under", install.Budget{Tokens: i64(5), GPUSeconds: i64(1)}, runrecord.Usage{Tokens: 5, GPUSeconds: 2}, []cost.Dimension{cost.DimGPUSeconds}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tc.want, cost.OverBudget(tc.budget, tc.actual)); diff != "" {
				t.Errorf("OverBudget (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRecordSession_ReplayOfAnotherFeatureLeaksNoCharge(t *testing.T) { // COST-5
	t.Parallel()
	eachLedger(t, func(t *testing.T, r *rig) {
		t.Helper()
		ctx := t.Context()
		end := cost.SessionEnd{RequestID: "req-shared", Outcome: runrecord.OutcomeSucceeded, Tokens: 5}
		if _, err := r.m.RecordSession(ctx, cost.Attribution{Repo: costtest.Listed, Feature: "I_a"}, end); err != nil {
			t.Fatal(err)
		}
		got, err := r.m.RecordSession(ctx, cost.Attribution{Repo: costtest.Listed, Feature: "I_b"}, end)
		if err != nil || got.Repeats != 1 || len(got.Charges) != 0 {
			t.Errorf("replay by another feature: %+v, %v; want a repeat and no charge", got, err)
		}
	})
}
