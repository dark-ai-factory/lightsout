// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/store"
)

// transferredReceipts are the comments at a place that carry the new place's marker for the feature. A transferred
// issue also carries the old place's receipts, so the marker prefix is what tells them apart.
func (r *rig) transferredReceipts(node string, b forge.RepoID, m int) []string {
	r.t.Helper()
	cs, err := r.fg.ListComments(r.t.Context(), b, m)
	if err != nil {
		r.t.Fatal(err)
	}
	prefix := "<!-- lightsout:acceptance:" + node + "@" + string(b) + "#"
	var out []string
	for i := range cs {
		if strings.HasPrefix(cs[i].Body, prefix) {
			out = append(out, cs[i].Body)
		}
	}
	return out
}

// runIDsOf is every run ID a feature row names: the current run and the history.
func (r *rig) runIDsOf() []string {
	r.t.Helper()
	v := r.row()
	var ids []string
	if v.Current != nil {
		ids = append(ids, v.Current.RunID)
	}
	for _, h := range v.History {
		var x struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(h, &x); err != nil {
			r.t.Fatal(err)
		}
		ids = append(ids, x.RunID)
	}
	return ids
}

// receiptAtRepairLimit is the transferred receipt of a feature blocked at the repair limit.
func receiptAtRepairLimit(t *testing.T) {
	t.Parallel()
	r := cappedRig(t)
	oldRepo, n, node := r.repo, r.issue.Number, r.issue.NodeID
	b := r.otherRepo()
	moved := r.transfer(oldRepo, n, b)
	m := moved.Number

	// The plan still names the old place: parked, nothing posted.
	r.mustRereadAt(b, m)
	if got := r.transferredReceipts(node, b, m); len(got) != 0 {
		t.Fatalf("%d receipts at the new place while the plan named the old one", len(got))
	}
	r.movePlan(b, m)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	got := r.transferredReceipts(node, b, m)
	if len(got) == 0 {
		t.Fatal("no receipt at the new place")
	}
	first := got[0]
	if !strings.HasPrefix(first, "<!-- lightsout:acceptance:"+node+"@"+string(b)+"#"+strconv.Itoa(m)) || !strings.HasSuffix(strings.SplitN(first, "\n", 2)[0], ":transferred -->") {
		t.Errorf("marker line of %q", first)
	}
	mustContain(t, "the transferred receipt", first, "transferred from issue "+strconv.Itoa(n)+" in `"+fake.DefaultOwner+"/app`, which was blocked at the repair limit after 2 repairs")
	mustContain(t, "the transferred receipt", first, "Its scenarios were approved again here, so the repair budget starts again (2 repairs)")
	mustNotContain(t, "the transferred receipt", first, `\x23`)
	mustNotContain(t, "the transferred receipt", first, "The plan was approved again")
	mustNotContain(t, "the transferred receipt", first, canary)
	count := 0
	for _, g := range got {
		if strings.Contains(strings.SplitN(g, "\n", 2)[0], ":transferred -->") {
			count++
		}
	}
	if count != 1 {
		t.Errorf("%d transferred receipts after repeated re-reads, want exactly one", count)
	}
	recs := r.transferredRecords()
	if len(recs) != 1 || recs[0]["prior_state"] != "blocked" || recs[0]["prior_wait_reason"] != "repair-cap" {
		t.Errorf("records = %v", recs)
	}
}

func TestTransfer_ReceiptShowsPriorState(t *testing.T) { // PIP-15, SEC-10
	t.Parallel()
	t.Run("blocked at the repair limit", receiptAtRepairLimit)
	cases := []struct {
		name    string
		setup   func(r *rig)
		want    string
		carried bool
		// overflow is a receipt that says the feature stays blocked, not that the budget starts again.
		overflow bool
	}{
		{"running", func(r *rig) {
			r.startedRun()
		}, "which had an acceptance run in progress.", false, false},
		{"passed after one repair", func(r *rig) {
			r.startedRun()
			r.failAndRepair()
			r.repairMerge(103, sha4)
			r.mustReread()
			r.wantState("running")
			r.finishRun(allPass())
			r.wantState("passed")
		}, "which had passed acceptance, after 1 repair.", false, false},
		{"merge ledger full", func(r *rig) {
			r.startedRun()
			for i := range 65 {
				r.observe(2000+i, "x", sha4, true)
			}
			r.mustReread()
			if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
				r.t.Fatalf("row = %+v", v)
			}
		}, "which was blocked because too many merges were attributed to it.", false, true},
		{"repairing", func(r *rig) {
			r.startedRun()
			r.failAndRepair()
		}, "which was being repaired after 1 repair.", false, false},
		{"passed", func(r *rig) {
			r.startedRun()
			r.finishRun(allPass())
		}, "which had passed acceptance.", false, false},
		{"merged without a pass", func(r *rig) {
			r.startedRun()
			r.observe(12, "x", sha4, false)
			r.mustReread()
			if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
				r.t.Fatalf("row = %+v", v)
			}
		}, "which was blocked because a pull request merged without a published Verify pass.", true, false},
		{"runner unavailable", func(r *rig) {
			r.startedRun()
			for range 2 {
				r.clock.Advance(61 * time.Minute)
				r.mustReread()
			}
			jobs := r.disp.all()
			if _, err := r.ho.Open(r.t.Context(), holdout.Credential("runner:"+jobs[2].Assignment), jobs[2].RunID, 3); err != nil {
				r.t.Fatal(err)
			}
			r.clock.Advance(31 * time.Minute)
			r.mustReread()
			if v := r.wantState("blocked"); v.WaitReason != "runner-unavailable" {
				r.t.Fatalf("row = %+v", v)
			}
		}, "which was blocked because no runner reported.", false, false},
		{"waiting", func(r *rig) {
			r.mergePR(101, "a", sha1, true)
			r.mustReread()
			r.wantState("waiting")
		}, "which was waiting for acceptance.", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tc.setup(r)
			node := r.issue.NodeID
			b := r.otherRepo()
			moved := r.transfer(r.repo, r.issue.Number, b)
			r.movePlan(b, moved.Number)
			r.mustRereadAt(b, moved.Number)
			r.mustRereadAt(b, moved.Number)
			got := r.transferredReceipts(node, b, moved.Number)
			if len(got) == 0 {
				t.Fatal("no receipt at the new place")
			}
			mustContain(t, "the transferred receipt", got[0], tc.want)
			if tc.overflow {
				mustNotContain(t, "the transferred receipt", got[0], "starts again")
			} else {
				mustContain(t, "the transferred receipt", got[0], "the repair budget starts again (2 repairs)")
			}
			carried := "Pull requests that merged without a published Verify pass at an earlier place still block"
			if tc.carried {
				mustContain(t, "the transferred receipt", got[0], carried)
			} else {
				mustNotContain(t, "the transferred receipt", got[0], carried)
			}
			mustNotContain(t, "the transferred receipt", got[0], canary)
		})
	}
}

func TestTransfer_ReceiptHaltedDefers(t *testing.T) { // SEC-6, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	node, fid := r.issue.NodeID, "f:"+r.issue.NodeID
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	m := moved.Number
	r.movePlan(b, m)

	before, _ := r.rowRaw(fid)
	r.halt.halted.Store(true)
	err := r.rereadAt(b, m)
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("error = %v, want a deferral wrapping ErrHalted", err)
	}
	if got := r.transferredReceipts(node, b, m); len(got) != 0 {
		t.Errorf("%d receipts posted while halted", len(got))
	}
	after, _ := r.rowRaw(fid)
	if !bytes.Equal(after.Payload, before.Payload) || after.Version != before.Version {
		t.Errorf("the row changed while halted:\n%s\n%s", before.Payload, after.Payload)
	}
	if n := len(r.transferredRecords()); n != 0 {
		t.Errorf("%d transferred records while halted", n)
	}

	r.halt.halted.Store(false)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	n := 0
	for _, g := range r.transferredReceipts(node, b, m) {
		if strings.Contains(strings.SplitN(g, "\n", 2)[0], ":transferred -->") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d transferred receipts after the resume, want one", n)
	}
}

func TestTransfer_CappedFeatureStartsFreshBudget(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := cappedRig(t)
	seq := r.row().Seq
	seen := r.runIDsOf()
	pages, repairs := len(r.pager.all()), len(r.repairs.all())
	oldRepo, n := r.repo, r.issue.Number
	b := r.otherRepo()
	moved := r.transfer(oldRepo, n, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	r.mustRereadAt(b, moved.Number)

	raw := r.rawPayload("f:" + r.issue.NodeID)
	var named struct {
		Repo  string `json:"repo"`
		Issue int    `json:"issue"`
	}
	if err := json.Unmarshal([]byte(raw), &named); err != nil {
		t.Fatal(err)
	}
	if named.Repo != string(b) || named.Issue != moved.Number {
		t.Fatalf("row names %s#%d, want %s#%d", named.Repo, named.Issue, b, moved.Number)
	}
	v := r.row()
	if v.State != "waiting" || v.Repairs != 0 || v.Pinned != "" || len(v.Refunded) != 0 || v.WaitReason == "repair-cap" || v.Seq != seq {
		t.Fatalf("row after the reset = %+v", v)
	}
	is, err := r.fg.GetIssue(t.Context(), b, moved.Number)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(is.Labels, "lightsout:acceptance-blocked") {
		t.Errorf("labels at the new place = %v", is.Labels)
	}

	r.readyAt(b, moved)
	r.mustReread()
	v = r.wantState("running")
	if v.Current.Basis != "initial" || slices.Contains(seen, v.Current.RunID) {
		t.Fatalf("run = %+v, want a new initial run (earlier runs %v)", v.Current, seen)
	}
	newRun := v.Current.RunID
	r.finishRun(failing("toggle"))
	v = r.wantState("repairing")
	if v.Repairs != 1 {
		t.Errorf("repairs = %d, want 1", v.Repairs)
	}
	reqs := r.repairs.all()
	if len(reqs) != repairs+1 {
		t.Fatalf("%d repair requests, want one more than %d", len(reqs), repairs)
	}
	if last := reqs[len(reqs)-1]; last.Round != 1 || last.Key != "acceptance-repair:"+newRun {
		t.Errorf("repair request = %+v", last)
	}
	if got := len(r.pager.all()); got != pages {
		t.Errorf("%d pages, want the count unchanged at %d", got, pages)
	}
	found := false
	for _, c := range r.comments() {
		found = found || strings.Contains(c.Body, "A repair was requested (1 of 2)")
	}
	if !found {
		t.Error("no repair receipt at the new place")
	}

	// A second round still repairs: the whole budget is fresh.
	r.repairMerge(203, strings.Repeat("6", 40))
	r.mustReread()
	r.wantState("running")
	if v = r.failAndRepair(); v.Repairs != 2 {
		t.Errorf("repairs = %d, want 2", v.Repairs)
	}

	// The fresh budget runs out too: the next failure blocks at the repair limit and pages the owner once.
	r.repairMerge(204, strings.Repeat("5", 40))
	r.mustReread()
	r.wantState("running")
	pagesBefore := len(r.pager.all())
	r.finishRun(failing("toggle"))
	if v = r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Errorf("row = %+v, want blocked at the repair limit", v)
	}
	if got := len(r.pager.all()); got != pagesBefore+1 {
		t.Errorf("%d pages, want %d", got, pagesBefore+1)
	}
}

// countTransferred is the number of transferred receipts among the comments.
func countTransferred(bodies []string) int {
	n := 0
	for _, g := range bodies {
		if strings.HasSuffix(strings.SplitN(g, "\n", 2)[0], ":transferred -->") {
			n++
		}
	}
	return n
}

func TestTransfer_ReceiptOnceAcrossResetConflict(t *testing.T) { // PIP-15, NFR-5
	t.Parallel()
	t.Run("conflict at the reset", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		a, n := r.repo, r.issue.Number
		node := r.issue.NodeID
		b := r.otherRepo()
		moved := r.transfer(a, n, b)
		m := moved.Number
		r.movePlan(b, m)
		fn, err := r.svc.RereadAcceptance(t.Context(), b, m)
		if err != nil {
			t.Fatal(err)
		}
		r.lateMerge(a, n, 55, sha4, false)
		if err := r.apply(fn); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("finish = %v, want store.ErrConflict", err)
		}
		if got := r.transferredReceipts(node, b, m); len(got) != 0 {
			t.Fatalf("%d receipts before the reset committed", len(got))
		}
		for range 3 {
			r.mustRereadAt(b, m)
		}
		got := r.transferredReceipts(node, b, m)
		if countTransferred(got) != 1 {
			t.Fatalf("%d transferred receipts, want exactly one", countTransferred(got))
		}
		mustContain(t, "the transferred receipt", got[0], "Pull requests that merged without a published Verify pass at an earlier place still block")
	})
	t.Run("conflict at the pass that posts it", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		a, n := r.repo, r.issue.Number
		node := r.issue.NodeID
		b := r.otherRepo()
		moved := r.transfer(a, n, b)
		m := moved.Number
		r.movePlan(b, m)
		r.mustRereadAt(b, m) // the reset commits and posts nothing
		if got := r.transferredReceipts(node, b, m); len(got) != 0 {
			t.Fatalf("%d receipts after the reset", len(got))
		}
		fn, err := r.svc.RereadAcceptance(t.Context(), b, m) // posts the receipt
		if err != nil {
			t.Fatal(err)
		}
		r.lateMerge(a, n, 55, sha4, false) // between the post and the commit
		if err := r.apply(fn); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("finish = %v, want store.ErrConflict", err)
		}
		for range 3 {
			r.mustRereadAt(b, m)
		}
		if got := r.transferredReceipts(node, b, m); countTransferred(got) != 1 {
			t.Fatalf("%d transferred receipts, want exactly one", countTransferred(got))
		}
		if raw := r.rawPayload("f:" + node); !strings.Contains(raw, `"pr":55`) || strings.Contains(raw, `"transferred"`) {
			t.Errorf("row = %s, want the merge carried and the note cleared", raw)
		}
	})
}

func TestTransfer_ReceiptBeforeAnyDispatch(t *testing.T) { // PIP-15, P6
	t.Parallel()
	r := cappedRig(t)
	node, oldRepo, n := r.issue.NodeID, r.repo, r.issue.Number
	b := r.otherRepo()
	moved := r.transfer(oldRepo, n, b)
	m := moved.Number
	r.readyAt(b, moved)
	jobs := len(r.disp.all())
	var atReceipt []int
	r.fg.setOnComment(func(body string) {
		if strings.Contains(strings.SplitN(body, "\n", 2)[0], ":transferred -->") {
			atReceipt = append(atReceipt, len(r.disp.all()))
		}
	})
	r.mustRereadAt(b, m) // the reset
	if got := len(r.disp.all()); got != jobs || len(atReceipt) != 0 {
		t.Fatalf("after the reset: %d jobs (was %d), %d receipts", got, jobs, len(atReceipt))
	}
	r.mustRereadAt(b, m) // the receipt, then the first run
	if len(atReceipt) != 1 || atReceipt[0] != jobs {
		t.Errorf("jobs at the receipt = %v, want one receipt with %d jobs", atReceipt, jobs)
	}
	r.mustRereadAt(b, m)
	if got := r.transferredReceipts(node, b, m); countTransferred(got) != 1 {
		t.Errorf("%d transferred receipts, want one", countTransferred(got))
	}
}

func TestTransfer_ReceiptHaltedAfterReset(t *testing.T) { // SEC-6, P6
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	node := r.issue.NodeID
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	m := moved.Number
	r.readyAt(b, moved)
	r.mustRereadAt(b, m) // the reset commits
	jobs := len(r.disp.all())

	r.halt.halted.Store(true)
	err := r.rereadAt(b, m)
	var re *loop.RetryError
	if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
		t.Fatalf("error = %v, want a deferral wrapping ErrHalted", err)
	}
	if got := r.transferredReceipts(node, b, m); len(got) != 0 {
		t.Errorf("%d receipts posted while halted", len(got))
	}
	if got := len(r.disp.all()); got != jobs {
		t.Errorf("%d jobs while halted, want %d", got, jobs)
	}

	r.halt.halted.Store(false)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	if got := r.transferredReceipts(node, b, m); countTransferred(got) != 1 {
		t.Errorf("%d transferred receipts after the resume, want one", countTransferred(got))
	}
}

func TestTransfer_ReceiptNamesOldRepoByID(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	node, a, n := r.issue.NodeID, r.repo, r.issue.Number
	b := r.otherRepo()
	moved := r.transfer(a, n, b)
	m := moved.Number
	r.movePlan(b, m)
	r.fg.failRepo(a, forge.ErrNotFound)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	got := r.transferredReceipts(node, b, m)
	if len(got) == 0 {
		t.Fatal("no receipt")
	}
	mustContain(t, "the transferred receipt", got[0], "transferred from issue "+strconv.Itoa(n)+" in the repository with ID "+markdown.Code(string(a), 200))
	mustNotContain(t, "the transferred receipt", got[0], "`"+fake.DefaultOwner)
}

func TestTransfer_ReceiptOverflowStaysBlocked(t *testing.T) { // PIP-3, PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	for i := range 65 {
		r.observe(2000+i, "x", sha4, true)
	}
	node := r.issue.NodeID
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	m := moved.Number
	r.movePlan(b, m)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	got := r.transferredReceipts(node, b, m)
	if countTransferred(got) != 1 {
		t.Fatalf("%d receipts", len(got))
	}
	mustContain(t, "the transferred receipt", got[0], "The feature stays blocked here because too many merges were attributed to it at an earlier place, until the owner resolves it.")
	mustNotContain(t, "the transferred receipt", got[0], "starts again")
	mustNotContain(t, "the transferred receipt", got[0], "starts over")
}

func TestTransfer_ReceiptPostedWhenNewIssueClosed(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	node := r.issue.NodeID
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	m := moved.Number
	if err := r.fg.SetIssueState(t.Context(), b, m, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.movePlan(b, m)
	jobs := len(r.disp.all())
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	if got := r.transferredReceipts(node, b, m); countTransferred(got) != 1 {
		t.Errorf("%d transferred receipts, want one", countTransferred(got))
	}
	if got := len(r.disp.all()); got != jobs {
		t.Errorf("%d jobs, want %d", got, jobs)
	}
}

func TestTransfer_NewPlacePassNeverQualifiesOldPlace(t *testing.T) { // PIP-3, PIP-15, SEC-10
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, r *rig)
	}{
		{"passed at the old place first", func(t *testing.T, r *rig) {
			t.Helper()
			r.startedRun()
			r.finishRun(allPass())
			if q := r.qualReason(); !q.Passed {
				t.Fatalf("control: qualification at the old place = %+v", q)
			}
		}},
		{"blocked at the old place by a merge without a pass", func(t *testing.T, r *rig) {
			t.Helper()
			r.startedRun()
			r.observe(12, "x", sha4, false)
			r.mustReread()
			if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
				t.Fatalf("row = %+v", v)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, obs := observedRig(t)
			tc.setup(t, r)
			oldRepo, n, orig := r.repo, r.issue.Number, r.issue
			seen := len(obs.calls())
			b := r.otherRepo()
			moved := r.transfer(oldRepo, n, b)
			m := moved.Number
			r.movePlan(b, m)
			r.mustRereadAt(b, m)
			r.readyAt(b, moved)
			r.mustReread()
			r.finishRun(allPass())
			r.wantState("passed")

			if q := r.qualAt(b, m); !q.Passed {
				t.Fatalf("qualification at the new place = %+v", q)
			}
			calls := obs.calls()
			if len(calls) != seen+1 || calls[len(calls)-1].Repo != b || calls[len(calls)-1].Number != m {
				t.Fatalf("observations = %+v, want the last at %s#%d", calls, b, m)
			}
			for _, c := range calls[seen:] {
				if c.Repo == oldRepo {
					t.Errorf("an observation after the transfer names the old repo: %+v", c)
				}
			}

			r.wantOldPlaceDenied(obs, oldRepo, n, b, m, orig)
		})
	}
}

// wantOldPlaceDenied checks that the old place never qualifies once the feature passed at the new one, under every
// kind of stale answer, and that a stale re-read at the old place changes nothing.
func (r *rig) wantOldPlaceDenied(obs *recordingObserver, oldRepo forge.RepoID, n int, b forge.RepoID, m int, orig forge.Issue) {
	t := r.t
	t.Helper()
	notPassed := func(label, reason string) {
		t.Helper()
		q, err := r.svc.Qualification(t.Context(), oldRepo, n)
		if err != nil || q.Passed || q.Reason != reason {
			t.Errorf("%s: qualification at the old place = %+v, %v; want %s", label, q, err, reason)
		}
	}
	notPassed("the forge no longer has the issue", acceptance.QualNoPlan)

	r.fg.redirect(func(i *forge.Issue, _ *error) { i.Repo, i.Number = b, m })
	notPassed("the forge answers at the new place", acceptance.QualNoPlan)

	r.fg.redirect(func(i *forge.Issue, e *error) { *i, *e = orig, nil })
	notPassed("a stale forge, the plan names the new place", acceptance.QualNoPlan)

	// A re-read at the old place under the stale forge changes nothing.
	fid := "f:" + orig.NodeID
	rowBefore, _ := r.rowRaw(fid)
	records, observed := len(r.acceptanceAudit("")), len(obs.calls())
	r.mustRereadAt(oldRepo, n)
	rowAfter, _ := r.rowRaw(fid)
	if !bytes.Equal(rowAfter.Payload, rowBefore.Payload) || rowAfter.Version != rowBefore.Version {
		t.Errorf("a stale re-read changed the row:\n%s\n%s", rowBefore.Payload, rowAfter.Payload)
	}
	if got := len(r.acceptanceAudit("")); got != records {
		t.Errorf("%d new audit records from a stale re-read", got-records)
	}
	if got := len(obs.calls()); got != observed {
		t.Errorf("%d new observations from a stale re-read", got-observed)
	}

	// The plan edited to name the old place: the feature row names the new one.
	var saved intake.PlanView
	r.plans.edit(func(v *intake.PlanView) {
		saved = *v
		v.Repo, v.Number = oldRepo, n
	})
	notPassed("the plan names the old place", acceptance.QualNotPassed)
	r.plans.edit(func(v *intake.PlanView) { *v = saved })
	notPassed("the plan restored", acceptance.QualNoPlan)
}

// hops is the world after secondHop: places a, b, c with the issue numbers n, m, k there.
type hops struct {
	r       *rig
	node    string
	a, b, c forge.RepoID
	n, m, k int
}

// secondHop moves a capped feature A -> B (reset at B, receipt not yet posted) and then B -> C, optionally halting
// the factory between the two. It returns the third repository and the issue number there.
func secondHop(t *testing.T, halted bool) hops {
	t.Helper()
	return secondHopTo(t, halted, false, false)
}

// secondHopTo is secondHop with a choice of destination: the original repository when back is set (the feature
// gets a new number there), else a third one. failB makes the lookup of B fail between the two resets.
func secondHopTo(t *testing.T, halted, back, failB bool) hops {
	t.Helper()
	r := cappedRig(t)
	a, n, node := r.repo, r.issue.Number, r.issue.NodeID
	b := r.otherRepo()
	moved := r.transfer(a, n, b)
	m := moved.Number
	r.movePlan(b, m)
	r.mustRereadAt(b, m) // the reset only: the note is pending
	if halted {
		r.halt.halted.Store(true)
		err := r.rereadAt(b, m)
		var re *loop.RetryError
		if !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("error = %v, want a deferral wrapping ErrHalted", err)
		}
	}
	if failB {
		r.fg.failRepo(b, errors.New("boom"))
	}
	c := a
	if !back {
		var err error
		c, err = r.fg.AddRepo(t.Context(), "third", false)
		if err != nil {
			t.Fatal(err)
		}
	}
	k := r.transfer(b, m, c).Number
	if halted {
		r.halt.halted.Store(false)
	}
	r.mustRereadAt(b, m) // drops the number: the issue moved on
	r.movePlan(c, k)
	r.mustRereadAt(c, k)
	r.mustRereadAt(c, k)
	return hops{r: r, node: node, a: a, b: b, c: c, n: n, m: m, k: k}
}

func TestTransfer_PendingNoteSurvivesSecondTransfer(t *testing.T) { // PIP-15, P6, SEC-10
	t.Parallel()
	for _, halted := range []bool{false, true} {
		t.Run("halted="+strconv.FormatBool(halted), func(t *testing.T) {
			t.Parallel()
			h := secondHop(t, halted)
			r, node, a, b, c, n, m, k := h.r, h.node, h.a, h.b, h.c, h.n, h.m, h.k
			// The issue left B, so the forge no longer lists its comments; none was ever posted there.
			if cs, err := r.fg.ListComments(t.Context(), b, m); err == nil {
				t.Errorf("%d comments at the intermediate place, want the issue gone", len(cs))
			} else if !errors.Is(err, forge.ErrNotFound) {
				t.Fatal(err)
			}
			got := r.transferredReceipts(node, c, k)
			if countTransferred(got) != 1 {
				t.Fatalf("%d transferred receipts at C, want exactly one", countTransferred(got))
			}
			mustContain(t, "the transferred receipt", got[0], "transferred from issue "+strconv.Itoa(n)+" in `"+fake.DefaultOwner+"/app`, which was blocked at the repair limit after 2 repairs")
			recs := r.transferredRecords()
			if len(recs) != 2 {
				t.Fatalf("records = %v, want two", recs)
			}
			if recs[1]["via_repo"] != string(b) || recs[1]["via_issue"] != strconv.Itoa(m) || recs[1]["from_repo"] != string(a) ||
				recs[1]["prior_state"] != "blocked" || recs[1]["prior_wait_reason"] != "repair-cap" || recs[1]["repairs_dropped"] != "2" {
				t.Errorf("second record = %v", recs[1])
			}
			if _, ok := recs[0]["via_repo"]; ok {
				t.Errorf("first record names a via place: %v", recs[0])
			}
		})
	}
}

func TestTransfer_SecondHopSkipsIntermediateLookup(t *testing.T) { // PIP-15, P6, SEC-10
	t.Parallel()
	h := secondHopTo(t, false, false, true) // the reset at C would fail if B were looked up
	got := h.r.transferredReceipts(h.node, h.c, h.k)
	if countTransferred(got) != 1 {
		t.Fatalf("%d transferred receipts at C, want exactly one", countTransferred(got))
	}
	mustContain(t, "the transferred receipt", got[0], "transferred from issue "+strconv.Itoa(h.n)+" in `"+fake.DefaultOwner+"/app`")
}

func TestTransfer_SecondHopBackToOrigin(t *testing.T) { // PIP-15, P6, SEC-10
	t.Parallel()
	h := secondHopTo(t, false, true, false)
	r, node, a, b, n, m, k := h.r, h.node, h.a, h.b, h.n, h.m, h.k
	got := r.transferredReceipts(node, a, k)
	if countTransferred(got) != 1 {
		t.Fatalf("%d transferred receipts at (a, k), want exactly one", countTransferred(got))
	}
	mustContain(t, "the transferred receipt", got[0], "transferred from issue "+strconv.Itoa(n)+" in `"+fake.DefaultOwner+"/app`, which was blocked at the repair limit after 2 repairs")
	recs := r.transferredRecords()
	if len(recs) != 2 {
		t.Fatalf("records = %v, want two", recs)
	}
	if recs[1]["via_repo"] != string(b) || recs[1]["via_issue"] != strconv.Itoa(m) || recs[1]["from_repo"] != string(a) ||
		recs[1]["from_issue"] != strconv.Itoa(n) || recs[1]["repairs_dropped"] != "2" {
		t.Errorf("second record = %v", recs[1])
	}
}

func TestTransfer_OldRepoLookupErrors(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"forbidden", forge.ErrForbidden},
		{"invalid", forge.ErrInvalid},
		{"unsupported", forge.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.startedRun()
			node, a, n := r.issue.NodeID, r.repo, r.issue.Number
			b := r.otherRepo()
			m := r.transfer(a, n, b).Number
			r.movePlan(b, m)
			r.fg.failRepo(a, tc.err)
			r.mustRereadAt(b, m)
			r.mustRereadAt(b, m)
			got := r.transferredReceipts(node, b, m)
			if countTransferred(got) != 1 {
				t.Fatalf("%d transferred receipts", countTransferred(got))
			}
			mustContain(t, "the transferred receipt", got[0], "in the repository with ID "+markdown.Code(string(a), 200))
		})
	}
	t.Run("retryable error fails the pass", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		node, a, n := r.issue.NodeID, r.repo, r.issue.Number
		fid := "f:" + node
		b := r.otherRepo()
		m := r.transfer(a, n, b).Number
		r.movePlan(b, m)
		boom := errors.New("boom")
		r.fg.failRepo(a, boom)
		before, _ := r.rowRaw(fid)
		err := r.rereadAt(b, m)
		if err == nil || !errors.Is(err, boom) {
			t.Fatalf("error = %v, want one wrapping the lookup error", err)
		}
		after, _ := r.rowRaw(fid)
		if !bytes.Equal(after.Payload, before.Payload) || after.Version != before.Version {
			t.Errorf("the row changed:\n%s\n%s", before.Payload, after.Payload)
		}
		if got := len(r.transferredRecords()); got != 0 {
			t.Errorf("%d transferred records", got)
		}
		if got := r.transferredReceipts(node, b, m); len(got) != 0 {
			t.Errorf("%d receipts", len(got))
		}
		r.fg.failRepo(a, nil)
		r.mustRereadAt(b, m)
		if got := len(r.transferredRecords()); got != 1 {
			t.Fatalf("%d transferred records after the retry, want one", got)
		}
		r.mustRereadAt(b, m)
		got := r.transferredReceipts(node, b, m)
		if countTransferred(got) != 1 {
			t.Fatalf("%d transferred receipts, want one", countTransferred(got))
		}
		mustContain(t, "the transferred receipt", got[0], "in `"+fake.DefaultOwner+"/app`")
	})
}
