// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// mergeUnseen merges the pull request's candidate at the rig's current time, as the forge would.
func (r *rig) mergeUnseen(pr int, cand string) {
	r.t.Helper()
	m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
	if err := r.fg.RecordMerge(r.t.Context(), r.repo, m); err != nil {
		r.t.Fatal(err)
	}
}

func TestRereadRepo_MergesBeforeFirstPassAreBaseline_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.mergeUnseen(pr, cand)
		// The merge is older than the first pass's start by more than the watch margin (a minute).
		r.clock.Advance(5 * time.Minute)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		check := func(when string) {
			t.Helper()
			if n := r.auditCount("merge-without-verdict"); n != 0 {
				t.Errorf("%s: merge-without-verdict records = %d, want 0 for a merge from before the first pass", when, n)
			}
			if len(r.rec.merges) != 0 {
				t.Errorf("%s: merge observer calls = %+v, want none", when, r.rec.merges)
			}
			if l := r.labels(pr); slices.Contains(l, "merged") {
				t.Errorf("%s: labels = %v, want no merged label", when, l)
			}
		}
		check("first pass")
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		// A comment makes the pull request update again, so it is back in the window of recent merges.
		if _, err := r.fg.AddComment(t.Context(), r.repo, pr, r.carol, "thanks"); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		check("second pass")
	})
}

func TestRereadRepo_MergeAfterFirstPassStillBreach_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		r.mergeUnseen(pr, cand)
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want exactly 1", n)
		}
	})
}

func TestRereadRepo_MergeOfKnownPullRequestBeforeFirstPassIsRecorded_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if err := r.reread(pr); err != nil { // the factory now has a row for the pull request
			t.Fatal(err)
		}
		// A merge older than the repository's watched-since time, of a pull request the factory has a row for.
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol, At: r.clock.Now().Add(-time.Hour)}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want 1", n)
		}
		if len(r.rec.merges) != 1 {
			t.Errorf("merge observer calls = %+v, want one", r.rec.merges)
		}
		if l := r.labels(pr); !slices.Contains(l, "merged") {
			t.Errorf("labels = %v, want merged", l)
		}
	})
}

func TestRereadRepo_GroupsUnreadableStillRecordsMerges_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		r.mergeUnseen(pr, cand)
		if err := r.fg.InjectIncomplete(t.Context(), "MergeGroups"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		mode, reasons, _ := r.repoRowOf()
		if mode != string(verify.RulesRefused) || !slices.Contains(reasons, verify.ReasonQueueUnreadable) {
			t.Errorf("row = %s %v, want refused with %s", mode, reasons, verify.ReasonQueueUnreadable)
		}
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want 1: the merges were readable", n)
		}
	})
}

func TestRereadRepo_MergesUnreadableKeepsLiveGroups_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		if err := r.fg.InjectIncomplete(t.Context(), "ObservedMerges"); err != nil {
			t.Fatal(err)
		}
		before := r.wanted(verify.PRSubject(forgeName, r.repo, pr))
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil { // a cold start: no remembered groups
			t.Fatal(err)
		}
		mode, reasons, members := r.repoRowOf()
		if mode != string(verify.RulesRefused) || !slices.Contains(reasons, verify.ReasonMergesUnreadable) {
			t.Errorf("row = %s %v, want refused with %s", mode, reasons, verify.ReasonMergesUnreadable)
		}
		if len(members) != 1 || members[0] != pr {
			t.Errorf("stored members = %v, want the live group's [%d]", members, pr)
		}
		if after := r.wanted(verify.PRSubject(forgeName, r.repo, pr)); after <= before {
			t.Errorf("the live member was not woken (%d -> %d)", before, after)
		}
		r.ticks(2, pr)
		if r.successes(cand) != 0 || r.latest(cand).Conclusion != forge.ConclusionFailure {
			t.Errorf("the candidate was not failed: %+v", r.runs(cand))
		}
	})
}

func TestVerifyMember_UnreadableQueueRevokesOwnPublishedPass_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		_, _ = ready(t, r) // A
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil { // remembers the group {A}
			t.Fatal(err)
		}
		pb := r.addPR(r.alice, map[string]string{"svc/b/other.go": "package b\n"}, false)
		cb := r.queue(pb).Members[0].CandidateSHA
		r.passCI(cb)
		for range 3 { // B's own re-reads see the live group and publish
			r.clock.Advance(time.Second)
			if err := r.reread(pb); err != nil {
				t.Fatal(err)
			}
		}
		if r.candidateState(pb, cb) != "published" || r.latest(cb).Conclusion != forge.ConclusionSuccess {
			t.Fatalf("setup: state %s, %+v", r.candidateState(pb, cb), r.runs(cb))
		}
		if err := r.fg.InjectIncomplete(t.Context(), "MergeGroups"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if mode, _, members := r.repoRowOf(); mode != string(verify.RulesRefused) || slices.Contains(members, pb) {
			t.Fatalf("setup: row %s with remembered members %v", mode, members)
		}
		r.tick(pb)
		if r.latest(cb).Conclusion != forge.ConclusionFailure || r.candidateState(pb, cb) != "revoked" {
			t.Errorf("state %s, runs %+v: the published pass stands while the queue is unreadable", r.candidateState(pb, cb), r.runs(cb))
		}
	})
}

func TestReadRules_UnauditedShownEmptyBypassIsLightsOn_SEC2(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		unaudited bool
		want      verify.RulesMode
	}{
		{"unaudited reader", true, verify.RulesLightsOn},
		{"audited reader", false, verify.RulesDark},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The rules fake shows an empty bypass list and does not say it is unknown.
			r := newRig(t, memStore, func(o *rigOpts) { o.unaudited = tc.unaudited })
			r.clock.Advance(time.Second)
			if err := r.repoPass(); err != nil {
				t.Fatal(err)
			}
			mode, reasons, _ := r.repoRowOf()
			if mode != string(tc.want) {
				t.Fatalf("mode = %s %v, want %s", mode, reasons, tc.want)
			}
			if got := slices.Contains(reasons, verify.ReasonListHidden); got != tc.unaudited {
				t.Errorf("reasons = %v, bypass-list-unknown = %v, want %v", reasons, got, tc.unaudited)
			}
		})
	}
}

func TestVerifyMember_UnreadableQueueRevokesRebuiltPublishedPass_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pa, c1, _, g := readyGroup(t, r)
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil { // remembers the group {A at C1}
			t.Fatal(err)
		}
		r.eject(pa, g)
		pb := r.addPR(r.alice, map[string]string{"svc/b/other.go": "package b\n"}, false)
		g2 := r.queue(pb, pa) // A is rebuilt at C2
		for _, m := range g2.Members {
			r.passCI(m.CandidateSHA)
		}
		c2 := g2.Members[1].CandidateSHA
		if c2 == c1 {
			t.Fatal("setup: the candidate was not rebuilt")
		}
		r.rereadEach(4, pb, pa) // no repository pass: the row still remembers A at C1
		if r.candidateState(pa, c2) != "published" {
			t.Fatalf("setup: C2 state %s, runs %+v", r.candidateState(pa, c2), r.runs(c2))
		}
		if _, _, members := r.repoRowOf(); len(members) != 1 || members[0] != pa {
			t.Fatalf("setup: remembered members %v, want [%d]", members, pa)
		}
		if err := r.fg.InjectIncomplete(t.Context(), "MergeGroups"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if mode, _, _ := r.repoRowOf(); mode != string(verify.RulesRefused) {
			t.Fatalf("setup: mode %s", mode)
		}
		r.rereadEach(2, pa)
		if r.latest(c2).Conclusion != forge.ConclusionFailure || r.candidateState(pa, c2) != "revoked" {
			t.Errorf("C2 state %s, runs %+v: the rebuilt candidate's pass stands while the queue is unreadable", r.candidateState(pa, c2), r.runs(c2))
		}
	})
}

func TestRereadRepo_MergedDuringGroupsUnreadableNotEjected_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(2, pr)
		if r.candidateState(pr, cand) != "published" {
			t.Fatalf("setup: state %s", r.candidateState(pr, cand))
		}
		r.clock.Advance(time.Second)
		r.mergeUnseen(pr, cand)
		if err := r.fg.InjectIncomplete(t.Context(), "MergeGroups"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil { // the merge is recorded, the groups kept
			t.Fatal(err)
		}
		if err := r.fg.ClearIncomplete(t.Context(), "MergeGroups"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if st := r.candidateState(pr, cand); st != "published" {
			t.Errorf("candidate state = %s, want published: a merged member is not ejected", st)
		}
	})
}

func TestRereadRepo_EjectionDuringMergesUnreadableRecordedLater_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand, _, g := readyGroup(t, r)
		r.ticks(2, pr)
		if r.candidateState(pr, cand) != "published" {
			t.Fatalf("setup: state %s", r.candidateState(pr, cand))
		}
		r.eject(pr, g)
		if err := r.fg.InjectIncomplete(t.Context(), "ObservedMerges"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if err := r.reread(pr); err != nil {
			t.Fatal(err)
		}
		if err := r.fg.ClearIncomplete(t.Context(), "ObservedMerges"); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		r.tick(pr)
		if st := r.candidateState(pr, cand); st != "ejected" {
			t.Errorf("candidate state = %s, want ejected once the merges are readable", st)
		}
	})
}

func TestRereadRepo_LeftAndMergedDuringMergesUnreadableIsMergedNotEjected_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand, _, g := readyGroup(t, r)
		r.ticks(2, pr)
		r.eject(pr, g) // the member leaves the queue because it merged
		r.clock.Advance(time.Second)
		r.mergeUnseen(pr, cand)
		if err := r.fg.InjectIncomplete(t.Context(), "ObservedMerges"); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		if err := r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if err := r.fg.ClearIncomplete(t.Context(), "ObservedMerges"); err != nil {
			t.Fatal(err)
		}
		r.tick()
		r.tick()
		if st := r.candidateState(pr, cand); st == "ejected" {
			t.Errorf("candidate state = %s, want a merged member not ejected", st)
		}
		if len(r.rec.merges) != 1 {
			t.Errorf("merge observer calls = %+v, want the merge recorded once", r.rec.merges)
		}
	})
}

func TestRereadRepo_MergeAfterWatchFromBeforeFirstPassIsBreach_SEC2(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore, func(o *rigOpts) { o.watchFrom = true })
	pr, cand := ready(t, r)
	r.clock.Advance(time.Second)
	r.mergeUnseen(pr, cand)
	r.clock.Advance(time.Second)
	if err := r.repoPass(); err != nil {
		t.Fatal(err)
	}
	if n := r.auditCount("merge-without-verdict"); n != 1 {
		t.Errorf("merge-without-verdict records = %d, want exactly 1 for a merge after the factory started", n)
	}
}

func TestRereadRepo_MalformedWatchedSinceFailsClosed_SEC2(t *testing.T) {
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r) // the pull request has no verify row
		payload := `{"v":1,"rules_mode":"dark","rules_reasons":null,"rules_digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","read_at":"","groups":null,"watched_since":"garbage","checks":null}`
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, store.Row{
				Kind: store.KindVerify, ID: string(r.repo) + "/repo", Repo: string(r.repo), CurrentRevision: strings.Repeat("a", 64), SchemaVersion: 1, Payload: []byte(payload),
			}, 0, "")
			return perr
		})
		if err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(5 * time.Minute)
		r.mergeUnseen(pr, cand)
		r.clock.Advance(time.Second)
		if err = r.repoPass(); err != nil {
			t.Fatal(err)
		}
		if n := r.auditCount("merge-without-verdict"); n != 1 {
			t.Errorf("merge-without-verdict records = %d, want 1: an unparseable watched-since fails closed", n)
		}
	})
}

// rereadEach re-reads each pull request in order, n times, advancing the clock before each round and running no
// repository pass.
func (r *rig) rereadEach(n int, prs ...int) {
	r.t.Helper()
	for range n {
		r.clock.Advance(time.Second)
		for _, pr := range prs {
			if err := r.reread(pr); err != nil {
				r.t.Fatal(err)
			}
		}
	}
}
