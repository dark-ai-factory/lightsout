// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package ledgertest is the conformance suite every [runrecord.Ledger] must pass.
package ledgertest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/runrecord"
)

const (
	featA    = "I_feat1"
	teamEdge = "infra:edge"
	train1   = "train-1"
)

// Base is the instant the suite's records are dated from.
var Base = time.Date(2026, time.November, 3, 10, 0, 0, 0, time.UTC)

// ID returns a valid record ID for n.
func ID(n int) string {
	sum := sha256.Sum256([]byte("ledgertest-" + strconv.Itoa(n)))
	return hex.EncodeToString(sum[:])
}

// Session returns a valid session record with non-default values.
func Session(n int) runrecord.Record {
	return runrecord.Record{
		ID: ID(n), Source: runrecord.SourceSession, SourceRef: "session:req-" + strconv.Itoa(n), Repo: "github:77",
		Feature: featA, Change: "c1", PlanRevision: "pr1", Team: "payments:core", Role: "coder",
		Outcome: runrecord.OutcomeSucceeded, At: Base,
		Usage: runrecord.Usage{Tokens: 1000 + int64(n), GPUSeconds: 30 + int64(n)},
	}
}

// CIJob returns a valid CI job record with non-default values.
func CIJob(n int) runrecord.Record {
	r := Session(n)
	r.Source = runrecord.SourceCIJob
	r.SourceRef = "ci:run-" + strconv.Itoa(n) + "/1/job"
	r.Usage = runrecord.Usage{CISeconds: 90 + int64(n)}
	return r
}

type env struct {
	t *testing.T
	l runrecord.Ledger
}

func (e env) append(r runrecord.Record) (runrecord.Record, bool) {
	e.t.Helper()
	got, isNew, err := e.l.Append(e.t.Context(), r)
	if err != nil {
		e.t.Fatalf("Append(%s): %v", r.ID, err)
	}
	return got, isNew
}

func (e env) sum(f runrecord.Filter) runrecord.Totals {
	e.t.Helper()
	got, err := e.l.Sum(e.t.Context(), f)
	if err != nil {
		e.t.Fatalf("Sum(%+v): %v", f, err)
	}
	return got
}

func (e env) sumBy(f runrecord.Filter, d runrecord.Dim) map[string]runrecord.Totals {
	e.t.Helper()
	got, err := e.l.SumBy(e.t.Context(), f, d)
	if err != nil {
		e.t.Fatalf("SumBy(%+v, %s): %v", f, d, err)
	}
	return got
}

// Run runs the suite against fresh ledgers from newLedger.
func Run(t *testing.T, newLedger func(t *testing.T) runrecord.Ledger) {
	t.Helper()
	cases := []struct {
		name string
		fn   func(*testing.T, env)
	}{
		{"AppendIsIdempotentAndReturnsStored", appendIdempotent},
		{"ReplayWithOtherAttributionIsRepeat", replayOtherAttribution},
		{"ReplayWithOtherUsageOrOutcomeConflicts", replayConflicts},
		{"InvalidRecordsRefused", invalidRecords},
		{"FilterByFeatureChangePlanTeamTrain", filters},
		{"TimeWindowBoundsAreExact", timeWindow},
		{"InvalidFiltersRefused", invalidFilters},
		{"FailedShowsInAllAndFailed", failedCounted},
		{"TrainOnlyRecords", trainOnly},
		{"TestReconcile_TeamAndTrainTotals", reconcile},
		{"ConcurrentAppendCountsOnce", concurrent},
		{"SumByUnknownDimRefused", unknownDim},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.fn(t, env{t, newLedger(t)})
		})
	}
}

func appendIdempotent(t *testing.T, e env) {
	t.Helper()
	r := Session(1)
	got, isNew := e.append(r)
	if !isNew || diff(r, got) != "" {
		t.Fatalf("first append: new=%v diff=%s", isNew, diff(r, got))
	}
	got, isNew = e.append(r)
	if isNew || diff(r, got) != "" {
		t.Fatalf("replay: new=%v diff=%s", isNew, diff(r, got))
	}
	want := runrecord.Totals{All: r.Usage, Records: 1}
	if d := cmp.Diff(want, e.sum(runrecord.Filter{})); d != "" {
		t.Errorf("totals (-want +got):\n%s", d)
	}
}

func diff(a, b runrecord.Record) string { return cmp.Diff(a, b) }

func replayOtherAttribution(t *testing.T, e env) { // COST-5
	t.Helper()
	first := Session(2)
	e.append(first)
	for name, mod := range map[string]func(*runrecord.Record){
		"team":    func(r *runrecord.Record) { r.Team = "other:team" },
		"feature": func(r *runrecord.Record) { r.Feature = "I_feat2" },
		"change":  func(r *runrecord.Record) { r.Change = "c9" },
		"train":   func(r *runrecord.Record) { r.Train = "train-9" },
		"plan":    func(r *runrecord.Record) { r.PlanRevision = "pr9" },
		"role":    func(r *runrecord.Record) { r.Role = "qe" },
		"at":      func(r *runrecord.Record) { r.At = r.At.Add(time.Hour) },
	} {
		replay := first
		mod(&replay)
		got, isNew, err := e.l.Append(t.Context(), replay)
		if err != nil || isNew {
			t.Fatalf("%s: replay = new %v, err %v; want false, nil", name, isNew, err)
		}
		if d := diff(first, got); d != "" {
			t.Errorf("%s: stored attribution changed (-first +got):\n%s", name, d)
		}
	}
	if got := e.sum(runrecord.Filter{}); got.Records != 1 {
		t.Errorf("records = %d, want 1", got.Records)
	}
	if got := e.sum(runrecord.Filter{Team: "other:team"}); got.Records != 0 {
		t.Errorf("replay was counted under the new team: %+v", got)
	}
}

func replayConflicts(t *testing.T, e env) { // COST-5
	t.Helper()
	first := Session(3)
	e.append(first)
	for name, mod := range map[string]func(*runrecord.Record){
		"tokens":     func(r *runrecord.Record) { r.Usage.Tokens++ },
		"gpu":        func(r *runrecord.Record) { r.Usage.GPUSeconds++ },
		"outcome":    func(r *runrecord.Record) { r.Outcome = runrecord.OutcomeFailed },
		"source ref": func(r *runrecord.Record) { r.SourceRef = "session:other" },
		"repo":       func(r *runrecord.Record) { r.Repo = "github:78" },
		"source":     func(r *runrecord.Record) { r.Source = runrecord.SourceCIJob; r.Usage = runrecord.Usage{CISeconds: 5} },
	} {
		replay := first
		mod(&replay)
		if _, _, err := e.l.Append(t.Context(), replay); !errors.Is(err, runrecord.ErrConflict) {
			t.Errorf("%s: err = %v, want ErrConflict", name, err)
		}
	}
	want := runrecord.Totals{All: first.Usage, Records: 1}
	if d := cmp.Diff(want, e.sum(runrecord.Filter{})); d != "" {
		t.Errorf("conflicting replays were counted (-want +got):\n%s", d)
	}
}

func invalidRecords(t *testing.T, e env) {
	t.Helper()
	long := strings.Repeat("a", 257)
	cases := map[string]func(*runrecord.Record){
		"id short":                func(r *runrecord.Record) { r.ID = "abc" },
		"id upper":                func(r *runrecord.Record) { r.ID = strings.ToUpper(r.ID) },
		"unknown source":          func(r *runrecord.Record) { r.Source = "x" },
		"empty source ref":        func(r *runrecord.Record) { r.SourceRef = "" },
		"long source ref":         func(r *runrecord.Record) { r.SourceRef = long },
		"space in source ref":     func(r *runrecord.Record) { r.SourceRef = "a b" },
		"non-ascii repo":          func(r *runrecord.Record) { r.Repo = "répo" },
		"empty repo":              func(r *runrecord.Record) { r.Repo = "" },
		"long feature":            func(r *runrecord.Record) { r.Feature = long },
		"change without feature":  func(r *runrecord.Record) { r.Feature = ""; r.Train = "t1" },
		"long plan revision":      func(r *runrecord.Record) { r.PlanRevision = strings.Repeat("p", 129) },
		"bad train":               func(r *runrecord.Record) { r.Train = "a b" },
		"empty team":              func(r *runrecord.Record) { r.Team = "" },
		"long team":               func(r *runrecord.Record) { r.Team = strings.Repeat("t", 194) },
		"bad role":                func(r *runrecord.Record) { r.Role = "Coder" },
		"no feature or train":     func(r *runrecord.Record) { r.Feature = ""; r.Change = "" },
		"unknown outcome":         func(r *runrecord.Record) { r.Outcome = "maybe" },
		"zero at":                 func(r *runrecord.Record) { r.At = time.Time{} },
		"non-UTC at":              func(r *runrecord.Record) { r.At = r.At.In(time.FixedZone("x", 3600)) },
		"sub-microsecond at":      func(r *runrecord.Record) { r.At = r.At.Add(time.Nanosecond) },
		"negative tokens":         func(r *runrecord.Record) { r.Usage.Tokens = -1 },
		"negative gpu":            func(r *runrecord.Record) { r.Usage.GPUSeconds = -1 },
		"tokens too large":        func(r *runrecord.Record) { r.Usage.Tokens = runrecord.MaxTokens + 1 },
		"gpu too large":           func(r *runrecord.Record) { r.Usage.GPUSeconds = runrecord.MaxGPUSeconds + 1 },
		"session with CI seconds": func(r *runrecord.Record) { r.Usage.CISeconds = 1 },
		"negative CI":             func(r *runrecord.Record) { r.Usage.CISeconds = -1 },
		"CI seconds too large": func(r *runrecord.Record) {
			r.Source = runrecord.SourceCIJob
			r.Usage = runrecord.Usage{CISeconds: runrecord.MaxCISeconds + 1}
		},
		"CI job with tokens": func(r *runrecord.Record) {
			r.Source = runrecord.SourceCIJob
			r.Usage = runrecord.Usage{Tokens: 1, CISeconds: 5}
		},
		"CI job with GPU seconds": func(r *runrecord.Record) {
			r.Source = runrecord.SourceCIJob
			r.Usage = runrecord.Usage{GPUSeconds: 1, CISeconds: 5}
		},
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			r := Session(4)
			mod(&r)
			if _, _, err := e.l.Append(t.Context(), r); !errors.Is(err, runrecord.ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}
	if got := e.sum(runrecord.Filter{}); got.Records != 0 {
		t.Errorf("an invalid record was stored: %+v", got)
	}
	// The extremes themselves are valid.
	r := Session(5)
	r.Usage = runrecord.Usage{Tokens: runrecord.MaxTokens, GPUSeconds: runrecord.MaxGPUSeconds}
	e.append(r)
	c := CIJob(6)
	c.Usage = runrecord.Usage{CISeconds: runrecord.MaxCISeconds}
	e.append(c)
}

func filters(t *testing.T, e env) { // COST-5
	t.Helper()
	a := Session(10) // feature I_feat1, change c1, plan pr1, team payments:core
	b := Session(11)
	b.Change, b.PlanRevision = "c2", "pr2"
	c := Session(12)
	c.Feature, c.Change, c.Team, c.Train = "I_feat2", "", teamEdge, train1
	c.Outcome = runrecord.OutcomeFailed
	for _, r := range []*runrecord.Record{&a, &b, &c} {
		e.append(*r)
	}
	for name, tc := range map[string]struct {
		f    *runrecord.Filter
		want int64
	}{
		"all":          {&runrecord.Filter{}, 3},
		"feature":      {&runrecord.Filter{Feature: featA}, 2},
		"feature+chg":  {&runrecord.Filter{Feature: featA, Change: "c2"}, 1},
		"plan":         {&runrecord.Filter{PlanRevision: "pr2"}, 1},
		"team":         {&runrecord.Filter{Team: teamEdge}, 1},
		"train":        {&runrecord.Filter{Train: train1}, 1},
		"and":          {&runrecord.Filter{Feature: featA, Team: teamEdge}, 0},
		"unknown":      {&runrecord.Filter{Feature: "nope"}, 0},
		"team+train":   {&runrecord.Filter{Team: teamEdge, Train: train1}, 1},
		"feature+plan": {&runrecord.Filter{Feature: featA, PlanRevision: "pr1"}, 1},
	} {
		if got := e.sum(*tc.f).Records; got != tc.want {
			t.Errorf("%s: records = %d, want %d", name, got, tc.want)
		}
	}
}

func timeWindow(t *testing.T, e env) {
	t.Helper()
	for i, off := range []time.Duration{-time.Microsecond, 0, time.Microsecond, time.Hour - time.Microsecond, time.Hour} {
		r := Session(20 + i)
		r.At = Base.Add(off)
		e.append(r)
	}
	from, to := Base, Base.Add(time.Hour)
	for name, tc := range map[string]struct {
		f    *runrecord.Filter
		want int64
	}{
		"half open":       {&runrecord.Filter{From: from, To: to}, 3},
		"from only":       {&runrecord.Filter{From: from}, 4},
		"to only":         {&runrecord.Filter{To: to}, 4},
		"to is exclusive": {&runrecord.Filter{To: Base}, 1},
		"from+1us":        {&runrecord.Filter{From: from.Add(time.Microsecond)}, 3},
		"empty window":    {&runrecord.Filter{From: to, To: to}, 0},
	} {
		if got := e.sum(*tc.f).Records; got != tc.want {
			t.Errorf("%s: records = %d, want %d", name, got, tc.want)
		}
	}
}

func invalidFilters(t *testing.T, e env) {
	t.Helper()
	for name, f := range map[string]*runrecord.Filter{
		"change without feature": {Change: "c1"},
		"non-UTC from":           {From: Base.In(time.FixedZone("x", 3600))},
		"non-UTC to":             {To: Base.In(time.FixedZone("x", 3600))},
		"sub-microsecond from":   {From: Base.Add(time.Nanosecond)},
		"sub-microsecond to":     {To: Base.Add(time.Nanosecond)},
	} {
		if _, err := e.l.Sum(t.Context(), *f); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("Sum %s: err = %v, want ErrInvalid", name, err)
		}
		if _, err := e.l.SumBy(t.Context(), *f, runrecord.DimTeam); !errors.Is(err, runrecord.ErrInvalid) {
			t.Errorf("SumBy %s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func failedCounted(t *testing.T, e env) { // COST-5
	t.Helper()
	ok := Session(30)
	bad := Session(31)
	bad.Outcome = runrecord.OutcomeFailed
	e.append(ok)
	e.append(bad)
	got := e.sum(runrecord.Filter{Feature: featA})
	want := runrecord.Totals{
		All:     runrecord.Usage{Tokens: ok.Usage.Tokens + bad.Usage.Tokens, GPUSeconds: ok.Usage.GPUSeconds + bad.Usage.GPUSeconds},
		Failed:  bad.Usage,
		Records: 2,
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("totals (-want +got):\n%s", d)
	}
}

func trainOnly(t *testing.T, e env) { // COST-5
	t.Helper()
	r := CIJob(40)
	r.Feature, r.Change, r.PlanRevision, r.Train = "", "", "", "train-7"
	e.append(r)
	if got := e.sum(runrecord.Filter{Train: "train-7"}); got.All.CISeconds != r.Usage.CISeconds || got.Records != 1 {
		t.Errorf("Sum(train) = %+v", got)
	}
	byFeature := e.sumBy(runrecord.Filter{}, runrecord.DimFeature)
	if got := byFeature[""]; got.Records != 1 || got.All != r.Usage {
		t.Errorf("SumBy(feature)[\"\"] = %+v", got)
	}
}

func reconcile(t *testing.T, e env) { // COST-5
	t.Helper()
	n := 100
	add := func(mod func(*runrecord.Record)) {
		n++
		r := Session(n)
		if n%3 == 0 {
			r = CIJob(n)
		}
		r.At = Base.Add(time.Duration(n) * time.Minute)
		if n%4 == 0 {
			r.Outcome = runrecord.OutcomeFailed
		}
		mod(&r)
		e.append(r)
	}
	features := []string{"I_a", "I_b", "I_c"}
	teams := []string{"team:one", "team:two"}
	trains := []string{"", train1, "train-2"}
	for i := range 36 {
		f, tm, tr := features[i%3], teams[i%2], trains[i%3]
		add(func(r *runrecord.Record) { r.Feature, r.Team, r.Train, r.Change, r.PlanRevision = f, tm, tr, "", "" })
	}
	for i := range 8 { // featureless train records
		tm, tr := teams[i%2], trains[1+i%2]
		add(func(r *runrecord.Record) {
			r.Feature, r.Change, r.PlanRevision, r.Team, r.Train = "", "", "", tm, tr
			if r.Source == runrecord.SourceSession {
				r.Source, r.SourceRef, r.Usage = runrecord.SourceCIJob, "ci:x/"+strconv.Itoa(i), runrecord.Usage{CISeconds: 77}
			}
		})
	}
	for _, f := range []*runrecord.Filter{{}, {Team: "team:one"}, {Feature: "I_a"}, {From: Base.Add(105 * time.Minute)}} {
		checkReconciles(t, e, *f)
	}
	for _, tr := range trains[1:] {
		want := e.sum(runrecord.Filter{Train: tr})
		if got := e.sumBy(runrecord.Filter{}, runrecord.DimTrain)[tr]; cmp.Diff(want, got) != "" {
			t.Errorf("train %s: Sum = %+v, SumBy = %+v", tr, want, got)
		}
		if want.Records == 0 {
			t.Errorf("train %s has no records", tr)
		}
	}
}

func concurrent(t *testing.T, e env) { // COST-5
	t.Helper()
	r := Session(50)
	var wg sync.WaitGroup
	var mu sync.Mutex
	news := 0
	errs := []error{}
	for range 16 {
		wg.Go(func() {
			_, isNew, err := e.l.Append(t.Context(), r)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
			}
			if isNew {
				news++
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 || news != 1 {
		t.Errorf("new = %d, errors = %v; want exactly one new and no errors", news, errs)
	}
	if got := e.sum(runrecord.Filter{}); got.Records != 1 || got.All != r.Usage {
		t.Errorf("totals = %+v, want the record once", got)
	}
}

func unknownDim(t *testing.T, e env) {
	t.Helper()
	if _, err := e.l.SumBy(t.Context(), runrecord.Filter{}, "role"); !errors.Is(err, runrecord.ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}

// SumOf adds up the groups of a SumBy result, with checked arithmetic.
func SumOf(t *testing.T, groups map[string]runrecord.Totals) runrecord.Totals {
	t.Helper()
	var got runrecord.Totals
	for _, v := range groups {
		var err error
		if got.All, err = got.All.Add(v.All); err != nil {
			t.Fatal(err)
		}
		if got.Failed, err = got.Failed.Add(v.Failed); err != nil {
			t.Fatal(err)
		}
		got.Records += v.Records
	}
	return got
}

// checkReconciles requires the groups of every dimension to add up to Sum of the filter.
func checkReconciles(t *testing.T, e env, f runrecord.Filter) {
	t.Helper()
	want := e.sum(f)
	if want.Records == 0 {
		t.Fatalf("filter %+v selected nothing", f)
	}
	for _, d := range []runrecord.Dim{runrecord.DimFeature, runrecord.DimTeam, runrecord.DimTrain} {
		groups := e.sumBy(f, d)
		if _, ok := groups[""]; ok && d == runrecord.DimTeam {
			t.Errorf("empty team key in SumBy(%s)", d)
		}
		if diff := cmp.Diff(want, SumOf(t, groups)); diff != "" {
			t.Errorf("filter %+v dim %s: sum of groups != Sum (-Sum +groups):\n%s", f, d, diff)
		}
	}
}
