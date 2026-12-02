// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
)

func TestCheckAppendOnly(t *testing.T) { // NFR-4, INT-9
	t.Parallel()
	r1 := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	r2 := holdout.Revision("sha256:" + strings.Repeat("2", 64))
	newRev := func(st *holdout.State, mod func(*holdout.RevisionRecord)) {
		rec := &holdout.RevisionRecord{Revision: r2, Bundle: holdout.Bundle{Suite: suite, IntentRevision: intentV1}, Status: holdout.StatusProposed}
		mod(rec)
		st.Revisions[r2] = rec
	}
	cases := []struct {
		name     string
		mutate   func(*holdout.State)
		conflict bool
	}{
		{"unchanged", func(*holdout.State) {}, false},
		{"new proposed revision", func(st *holdout.State) { newRev(st, func(*holdout.RevisionRecord) {}) }, false},
		{"new run with a fresh attempt", func(st *holdout.State) {
			st.Runs["run-2"] = &holdout.RunState{Attempts: []holdout.AttemptState{{Number: 1, Assignment: "asg-9"}}}
		}, false},
		{"INT-6 new revision born active without a review", func(st *holdout.State) {
			newRev(st, func(r *holdout.RevisionRecord) { r.Status = holdout.StatusActive })
		}, true},
		{"INT-6 new revision born frozen", func(st *holdout.State) {
			newRev(st, func(r *holdout.RevisionRecord) { r.Status = holdout.StatusFrozen })
		}, true},
		{"INT-9 new revision born with a review", func(st *holdout.State) {
			newRev(st, func(r *holdout.RevisionRecord) {
				r.Review = &holdout.ReviewRecord{Verdict: holdout.VerdictApprove, IntentRevision: intentV1}
			})
		}, true},
		{"NFR-4 new run whose first attempt is opened with an outcome", func(st *holdout.State) {
			st.Runs["run-2"] = &holdout.RunState{Attempts: []holdout.AttemptState{
				{Number: 1, Assignment: "asg-9", Opened: true, Outcome: &holdout.Outcome{Passed: true}},
			}}
		}, true},
		{"NFR-4 abandoned attempt appended to an existing run", func(st *holdout.State) {
			st.Runs["run-1"].Attempts = append(st.Runs["run-1"].Attempts, holdout.AttemptState{Number: 3, Assignment: "asg-3", Abandoned: true})
		}, true},
		{"head and last reject are free", func(st *holdout.State) { st.Head, st.LastReject = "", []string{"SC-1"} }, false},
		{"same instant in another zone", func(st *holdout.State) {
			st.Revisions[r1].ProposedAt = st.Revisions[r1].ProposedAt.In(time.FixedZone("x", 3600))
		}, false},
		{"attestation replaced", func(st *holdout.State) {
			st.Revisions[r1].Attestation = &holdout.Attestation{Disclosed: map[string]bool{"case-a2": true, "z": true}}
		}, false},
		{"disclosure added", func(st *holdout.State) { st.Disclosed["z"] = true }, false},
		{"attempt appended", func(st *holdout.State) {
			st.Runs["run-1"].Attempts = append(st.Runs["run-1"].Attempts, holdout.AttemptState{Number: 3, Assignment: "asg-3"})
		}, false},
		{"unopened attempt opens, abandons and records", func(st *holdout.State) {
			a := &st.Runs["run-1"].Attempts[1]
			a.Opened, a.Session, a.Abandoned, a.Outcome = true, "s", true, &holdout.Outcome{Passed: true}
		}, false},
		{"revision removed", func(st *holdout.State) { delete(st.Revisions, r1) }, true},
		{"bundle changed", func(st *holdout.State) { st.Revisions[r1].Bundle.Scenarios[0].Private = []string{marker} }, true},
		{"author changed", func(st *holdout.State) { st.Revisions[r1].Author.Principal = marker }, true},
		{"review cleared", func(st *holdout.State) { st.Revisions[r1].Review = nil }, true},
		{"review changed", func(st *holdout.State) { st.Revisions[r1].Review.Reason = "other" }, true},
		{"attestation cleared", func(st *holdout.State) { st.Revisions[r1].Attestation = nil }, true},
		{"disclosure removed", func(st *holdout.State) { delete(st.Disclosed, "case-a2") }, true},
		{"run removed", func(st *holdout.State) { delete(st.Runs, "run-1") }, true},
		{"run record changed", func(st *holdout.State) { st.Runs["run-1"].Record.Assignment = marker }, true},
		{"attempt removed", func(st *holdout.State) { st.Runs["run-1"].Attempts = st.Runs["run-1"].Attempts[:1] }, true},
		{"attempt assignment changed", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Assignment = marker }, true},
		{"opened cleared", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Opened = false }, true},
		{"session changed", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Session = marker }, true},
		{"report by changed", func(st *holdout.State) { st.Runs["run-1"].Attempts[0].ReportBy = time.Time{} }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, after := fixedState(), fixedState()
			c.mutate(&after)
			err := holdout.CheckAppendOnly(&before, &after)
			switch {
			case !c.conflict && err != nil:
				t.Fatalf("got %v", err)
			case c.conflict && !errors.Is(err, holdout.ErrConflict):
				t.Fatalf("got %v, want ErrConflict", err)
			case err != nil && strings.Contains(err.Error(), marker):
				t.Errorf("the error echoes a value: %v", err)
			}
		})
	}
}

func TestCheckAppendOnly_StatusTransitions(t *testing.T) { // INT-9, INT-6
	t.Parallel()
	r1 := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	const (
		approved = "approved" // the fixture's own approving review
		rejected = "rejected" // a rejecting review
		none     = "none"     // no review
	)
	cases := []struct {
		name     string
		from, to holdout.Status
		review   string
		conflict bool
	}{
		{"proposed to active with approval", holdout.StatusProposed, holdout.StatusActive, approved, false},
		{"proposed to rejected with a reject review", holdout.StatusProposed, holdout.StatusRejected, rejected, false},
		{"active to stale", holdout.StatusActive, holdout.StatusStale, approved, false},
		{"active to frozen", holdout.StatusActive, holdout.StatusFrozen, approved, false},
		{"active to superseded", holdout.StatusActive, holdout.StatusSuperseded, approved, false},
		{"stale to superseded", holdout.StatusStale, holdout.StatusSuperseded, approved, false},
		{"frozen to superseded", holdout.StatusFrozen, holdout.StatusSuperseded, approved, false},
		{"proposed to active without a review", holdout.StatusProposed, holdout.StatusActive, none, true},
		{"proposed to active with a reject review", holdout.StatusProposed, holdout.StatusActive, rejected, true},
		{"proposed to rejected without a review", holdout.StatusProposed, holdout.StatusRejected, none, true},
		{"proposed to rejected with an approve review", holdout.StatusProposed, holdout.StatusRejected, approved, true},
		{"proposed to stale", holdout.StatusProposed, holdout.StatusStale, approved, true},
		{"rejected to active", holdout.StatusRejected, holdout.StatusActive, approved, true},
		{"rejected to proposed", holdout.StatusRejected, holdout.StatusProposed, approved, true},
		{"rejected to superseded", holdout.StatusRejected, holdout.StatusSuperseded, approved, true},
		{"superseded to active", holdout.StatusSuperseded, holdout.StatusActive, approved, true},
		{"frozen to active", holdout.StatusFrozen, holdout.StatusActive, approved, true},
		{"stale to active", holdout.StatusStale, holdout.StatusActive, approved, true},
		{"stale to frozen", holdout.StatusStale, holdout.StatusFrozen, approved, true},
		{"active to proposed", holdout.StatusActive, holdout.StatusProposed, approved, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			before, after := fixedState(), fixedState()
			for _, st := range []*holdout.State{&before, &after} {
				rec := st.Revisions[r1]
				switch c.review {
				case none:
					rec.Review = nil
				case rejected:
					rec.Review.Verdict = holdout.VerdictReject
				}
				rec.Status = c.from
			}
			after.Revisions[r1].Status = c.to
			err := holdout.CheckAppendOnly(&before, &after)
			switch {
			case !c.conflict && err != nil:
				t.Fatalf("got %v", err)
			case c.conflict && !errors.Is(err, holdout.ErrConflict):
				t.Fatalf("got %v, want ErrConflict", err)
			}
		})
	}
}

func TestCheckStorable(t *testing.T) { // NFR-4
	t.Parallel()
	r1 := holdout.Revision("sha256:" + strings.Repeat("1", 64))
	st := fixedState()
	if err := holdout.CheckStorable(suite, &st); err != nil {
		t.Fatalf("a valid state: %v", err)
	}
	cases := []struct {
		name   string
		suite  holdout.SuiteID
		mutate func(*holdout.State)
	}{
		{"bad suite", holdout.SuiteID{Repo: repo}, func(*holdout.State) {}},
		{"nul in the repo", holdout.SuiteID{Repo: repo + "\x00", Issue: 1}, func(*holdout.State) {}},
		{"nil revision", suite, func(st *holdout.State) { st.Revisions["x"] = nil }},
		{"key mismatch", suite, func(st *holdout.State) { st.Revisions["x"] = st.Revisions[r1] }},
		{"file bytes", suite, func(st *holdout.State) { st.Revisions[r1].Bundle.Files = []holdout.File{{Path: "a"}} }},
		{"status", suite, func(st *holdout.State) { st.Revisions[r1].Status = holdout.Status(marker) }},
		{"verdict", suite, func(st *holdout.State) { st.Revisions[r1].Review.Verdict = holdout.Verdict(marker) }},
		{"false disclosed", suite, func(st *holdout.State) { st.Disclosed[marker] = false }},
		{"attempt zero", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Number = 0 }},
		{"attempt repeat", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Number = 1 }},
		{"session unopened", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Session = "s" }},
		{"outcome unopened", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Outcome = &holdout.Outcome{} }},
		{"invalid utf-8", suite, func(st *holdout.State) { st.Revisions[r1].Review.Reason = marker + "\xff" }},
		{"nul", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[0].Session = marker + "\x00" }},
		{"suite issue past int32", holdout.SuiteID{Repo: repo, Issue: math.MaxInt32 + 1}, func(*holdout.State) {}},
		{"run suite issue past int32", suite, func(st *holdout.State) {
			st.Runs["run-1"].Record.Suite.Issue = math.MaxInt32 + 1
		}},
		{"attempt number past int32", suite, func(st *holdout.State) { st.Runs["run-1"].Attempts[1].Number = math.MaxInt32 + 1 }},
		{"run suite issue zero", suite, func(st *holdout.State) { st.Runs["run-1"].Record.Suite.Issue = 0 }},
		{"run suite issue below int32", suite, func(st *holdout.State) {
			st.Runs["run-1"].Record.Suite.Issue = math.MinInt32 - 1
		}},
		{"year 10000", suite, func(st *holdout.State) { st.Revisions[r1].ProposedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }},
		{"nanoseconds", suite, func(st *holdout.State) { st.Revisions[r1].Review.At = time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st := fixedState()
			c.mutate(&st)
			err := holdout.CheckStorable(c.suite, &st)
			if !errors.Is(err, holdout.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
			if strings.Contains(err.Error(), marker) {
				t.Errorf("the error echoes a value: %v", err)
			}
		})
	}
	for _, f := range [][]holdout.File{
		{{Path: "a\x00"}}, {{Path: "\xff"}}, {{Path: "a", Kind: "k\x00"}}, {{Path: "a", Kind: "\xff"}},
	} {
		if err := holdout.CheckStorableFiles(f); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("CheckStorableFiles(%+v): %v", f, err)
		}
	}
	big := make([]byte, holdout.MaxFileBytes+1)
	many := make([]holdout.File, holdout.MaxBundleBytes/holdout.MaxFileBytes+1)
	for i := range many {
		many[i] = holdout.File{Path: "a", Kind: holdout.KindTest, Bytes: big[:holdout.MaxFileBytes]}
	}
	for name, f := range map[string][]holdout.File{
		"file over MaxFileBytes":  {{Path: "a", Kind: holdout.KindTest, Bytes: big}},
		"sum over MaxBundleBytes": many,
		"path over MaxPathBytes":  {{Path: strings.Repeat("p", holdout.MaxPathBytes+1), Kind: holdout.KindTest}},
		"bogus kind":              {{Path: "a", Kind: "bogus"}},
		"empty kind":              {{Path: "a"}},
	} {
		err := holdout.CheckStorableFiles(f)
		if !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
	for name, f := range map[string][]holdout.File{
		"file of exactly MaxFileBytes":  {{Path: "a", Kind: holdout.KindFixture, Bytes: big[:holdout.MaxFileBytes]}},
		"path of exactly MaxPathBytes":  {{Path: strings.Repeat("p", holdout.MaxPathBytes), Kind: holdout.KindAssertion}},
		"sum of exactly MaxBundleBytes": many[:holdout.MaxBundleBytes/holdout.MaxFileBytes],
	} {
		if err := holdout.CheckStorableFiles(f); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bin := []holdout.File{{Path: "a", Kind: holdout.KindTest, Bytes: []byte{0, 0xff}}}
	if err := holdout.CheckStorableFiles(bin); err != nil {
		t.Errorf("binary bytes: %v", err)
	}
}

func TestNew_WholeMicroseconds(t *testing.T) { // NFR-4
	t.Parallel()
	cfg := func(ttl, maxRun time.Duration) holdout.Config {
		return holdout.Config{
			AllowNonDurable: true,
			LayerCaps:       holdouttest.LayerCaps(), Limits: holdouttest.FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: memholdout.New(), Verifier: fakeVerifier{m: workloads}, Intents: &fakeIntents{}, Issues: &holdouttest.Issues{}, Audit: &recordingAudit{},
			Clock: time.Now, GrantTTL: ttl, MaxRunDuration: maxRun,
		}
	}
	if _, err := holdout.New(cfg(time.Minute, time.Minute)); err != nil {
		t.Errorf("whole microseconds refused: %v", err)
	}
	if _, err := holdout.New(cfg(time.Minute/7, time.Minute)); err == nil {
		t.Error("a sub-microsecond grant ttl was accepted")
	}
	if _, err := holdout.New(cfg(time.Minute, time.Minute/7)); err == nil {
		t.Error("a sub-microsecond max run duration was accepted")
	}
}

func TestNew_RefusesNonDurableByDefault(t *testing.T) { // INT-6, NFR-4
	t.Parallel()
	cfg := func(b holdout.Backend, allow bool) holdout.Config {
		return holdout.Config{
			LayerCaps: holdouttest.LayerCaps(), Limits: holdouttest.FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: b, Verifier: fakeVerifier{m: workloads}, Intents: &fakeIntents{}, Issues: &holdouttest.Issues{}, Audit: &recordingAudit{},
			Clock: time.Now, MaxRunDuration: time.Minute, AllowNonDurable: allow,
		}
	}
	if _, err := holdout.New(cfg(memholdout.New(), false)); !errors.Is(err, holdout.ErrNotDurable) {
		t.Errorf("memory backend with the default config: %v, want ErrNotDurable", err)
	}
	if _, err := holdout.New(cfg(memholdout.New(), true)); err != nil {
		t.Errorf("memory backend with AllowNonDurable: %v", err)
	}
	if _, err := holdout.New(cfg(durableWrap{memholdout.New()}, false)); err != nil {
		t.Errorf("durable backend with the default config: %v", err)
	}
}
