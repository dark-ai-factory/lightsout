// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// subjectTxn records the subjects a transaction reads, in order.
type subjectTxn struct {
	store.Txn
	keys *[]store.SubjectKey
}

func (t subjectTxn) GetSubject(ctx context.Context, key store.SubjectKey) (store.Subject, error) {
	*t.keys = append(*t.keys, key)
	return t.Txn.GetSubject(ctx, key)
}

func TestApplyRepo_WakeOrderSorted(t *testing.T) { // NFR-5
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		p0 := r.addPR(r.alice, map[string]string{"svc/b/one.go": "package b\n"}, true)
		p1 := r.addPR(r.alice, map[string]string{"svc/b/two.go": "package b\n"}, true)
		// The lower pull request belongs to the higher feature, so the feature order differs from the pull request order.
		r.plans.mu.Lock()
		for pr, num := range map[int]int{p0: 5, p1: 3} {
			v := r.plans.by[pr]
			v.view.Node, v.view.Number = "I_node"+strconv.Itoa(num), num
			r.plans.by[pr] = v
		}
		r.plans.mu.Unlock()
		g := r.queue(p0, p1)
		r.tick() // the first repository pass: merges before it are baseline history
		r.clock.Advance(time.Second)
		for i, pr := range []int{p0, p1} {
			head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
			if err := r.fg.RecordMerge(t.Context(), r.repo, forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: g.Members[i].CandidateSHA, MergedBy: r.carol}); err != nil {
				t.Fatal(err)
			}
		}
		fn, err := r.v.RereadRepo(t.Context(), r.repo)
		if err != nil {
			t.Fatal(err)
		}
		var keys []store.SubjectKey
		if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error { return fn(ctx, subjectTxn{Txn: tx, keys: &keys}) }); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, k := range keys {
			switch k.Type {
			case "pr", "issue", "acceptance":
				got = append(got, k.Type+"/"+k.ID)
			}
		}
		want := []string{"pr/n" + strconv.Itoa(p0), "pr/n" + strconv.Itoa(p1), "issue/n3", "issue/n5", "acceptance/n3", "acceptance/n5"}
		if !slices.Equal(got, want) {
			t.Fatalf("subjects taken = %v, want %v", got, want)
		}
	})
}
