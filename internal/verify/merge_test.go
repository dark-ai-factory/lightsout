// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

func TestVerify_MergedPullRequest_WithPass(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		rec, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, pr)
		if err != nil || !ok || rec.Commit != cand || rec.Head != m.HeadSHA || !rec.HadPass || rec.At.IsZero() {
			t.Fatalf("MergedPullRequest = %+v, %v, %v; want the merge with a pass", rec, ok, err)
		}
	})
}

func TestVerify_MergedPullRequest_WithoutPassOrRow(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.tick()
		r.clock.Advance(time.Second)
		if _, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, 999); err != nil || ok {
			t.Errorf("no row: ok=%v err=%v", ok, err)
		}
		r.tick(pr)
		if _, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, pr); err != nil || ok {
			t.Errorf("a row that is not merged: ok=%v err=%v", ok, err)
		}
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		rec, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, pr)
		if err != nil || !ok || rec.HadPass || rec.Commit != cand {
			t.Fatalf("MergedPullRequest = %+v, %v, %v; want the merge without a pass", rec, ok, err)
		}
	})
}

func TestVerify_MergedPullRequest_MalformedTime(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			row, gerr := tx.Get(ctx, store.KindVerify, string(r.repo)+"/n"+strconv.Itoa(pr))
			if gerr != nil {
				return gerr
			}
			var raw map[string]any
			if uerr := json.Unmarshal(row.Payload, &raw); uerr != nil {
				return uerr
			}
			merged, _ := raw["merged"].(map[string]any)
			merged["at"] = "yesterday"
			if row.Payload, gerr = json.Marshal(raw); gerr != nil {
				return gerr
			}
			_, gerr = tx.Put(ctx, row, row.Version, row.CurrentRevision)
			return gerr
		})
		if err != nil {
			t.Fatal(err)
		}
		rec, ok, merr := r.v.MergedPullRequest(t.Context(), r.repo, pr)
		if merr == nil || ok || rec != (verify.MergeRecord{}) || strings.Contains(merr.Error(), "yesterday") {
			t.Errorf("MergedPullRequest = %+v, %v, %v; want a static error", rec, ok, merr)
		}
	})
}

func TestApplyRepo_WakesAcceptanceWithMerge(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.tick() // the first repository pass: merges before it are baseline history
		r.clock.Advance(time.Second)
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		if err := r.fg.RecordMerge(t.Context(), r.repo, forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}); err != nil {
			t.Fatal(err)
		}
		key := loop.AcceptanceSubject(forgeName, r.repo, 12)
		if n := r.wanted(key); n != 0 {
			t.Fatalf("acceptance wanted %d before the merge was recorded", n)
		}
		// The repository pass records the merge and wakes in one transaction: run its function against a store that
		// has not committed it yet.
		fn, err := r.v.RereadRepo(t.Context(), r.repo)
		if err != nil {
			t.Fatal(err)
		}
		var wantedInTx int64
		var mergedInTx bool
		probe := func(ctx context.Context, tx store.Txn) error {
			if ferr := fn(ctx, tx); ferr != nil {
				return ferr
			}
			s, gerr := tx.GetSubject(ctx, key)
			if gerr != nil {
				return gerr
			}
			wantedInTx = s.Wanted
			row, gerr := tx.Get(ctx, store.KindVerify, string(r.repo)+"/n"+strconv.Itoa(pr))
			mergedInTx = gerr == nil && strings.Contains(string(row.Payload), `"merged"`)
			return nil
		}
		if err = r.run(probe, nil); err != nil {
			t.Fatal(err)
		}
		if wantedInTx == 0 || !mergedInTx {
			t.Fatalf("in the merge's transaction: acceptance wanted %d, merge recorded %v", wantedInTx, mergedInTx)
		}
		if n := r.wanted(key); n == 0 {
			t.Error("the acceptance subject was not woken")
		}
		// A merge that belongs to no feature wakes no acceptance.
		if n := r.wanted(loop.AcceptanceSubject(forgeName, r.repo, 99)); n != 0 {
			t.Errorf("an unrelated acceptance subject was woken %d times", n)
		}
	})
}
