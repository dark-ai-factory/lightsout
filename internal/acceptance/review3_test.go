// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

// editRow rewrites a stored row's payload, the way a forged or corrupted row would be written.
func (r *rig) editRow(id string, edit func(m map[string]any)) {
	r.t.Helper()
	raw, ok := r.rowRaw(id)
	if !ok {
		r.t.Fatalf("no row %s", id)
	}
	var m map[string]any
	if err := json.Unmarshal(raw.Payload, &m); err != nil {
		r.t.Fatal(err)
	}
	edit(m)
	out, err := json.Marshal(m)
	if err != nil {
		r.t.Fatal(err)
	}
	raw.Payload = out
	if err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, raw, raw.Version, "")
		return perr
	}); err != nil {
		r.t.Fatal(err)
	}
}

// rereadAt is a re-read of the feature at a place, and its transaction.
func (r *rig) rereadAt(repo forge.RepoID, number int) error {
	r.t.Helper()
	fn, err := r.svc.RereadAcceptance(r.t.Context(), repo, number)
	if err != nil {
		return err
	}
	return r.apply(fn)
}

func (r *rig) mustRereadAt(repo forge.RepoID, number int) {
	r.t.Helper()
	if err := r.rereadAt(repo, number); err != nil {
		r.t.Fatalf("reread %s#%d: %v", repo, number, err)
	}
}

func (r *rig) openSetOf(repo forge.RepoID) []int {
	r.t.Helper()
	raw, ok := r.rowRaw("open:" + string(repo))
	if !ok {
		return nil
	}
	var o struct {
		Entries []struct {
			Number int `json:"number"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw.Payload, &o); err != nil {
		r.t.Fatal(err)
	}
	var out []int
	for _, e := range o.Entries {
		out = append(out, e.Number)
	}
	return out
}

// otherRepo adds a second repository.
func (r *rig) otherRepo() forge.RepoID {
	r.t.Helper()
	id, err := r.fg.AddRepo(r.t.Context(), "other", false)
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

// transfer moves the feature issue from one repository to another and returns it at its new place.
func (r *rig) transfer(from forge.RepoID, number int, to forge.RepoID) forge.Issue {
	r.t.Helper()
	i, err := r.fg.TransferIssue(r.t.Context(), from, number, to)
	if err != nil {
		r.t.Fatal(err)
	}
	return i
}

// movePlan makes intake's plan name a place. The plan is not handed off (its committed revision is the old one), so
// nothing starts there.
func (r *rig) movePlan(repo forge.RepoID, number int) {
	r.plans.edit(func(v *intake.PlanView) {
		v.Repo, v.Number, v.Revision = repo, number, "plan-r2"
	})
}

func (r *rig) transferredRecords() []map[string]string {
	var out []map[string]string
	es := r.acceptanceAudit("")
	for i := range es {
		if es[i].Attrs["basis"] == "transferred" {
			out = append(out, es[i].Attrs)
		}
	}
	return out
}

func (r *rig) rawPayload(id string) string {
	r.t.Helper()
	row, ok := r.rowRaw(id)
	if !ok {
		r.t.Fatalf("no row %s", id)
	}
	return string(row.Payload)
}

func (r *rig) qualAt(repo forge.RepoID, number int) acceptance.Qualification {
	r.t.Helper()
	q, err := r.svc.Qualification(r.t.Context(), repo, number)
	if err != nil {
		r.t.Fatal(err)
	}
	return q
}

// ---- step 3 and 4: the run ID is bound, the live intent and place are checked ----

func TestQualification_RunIDRebindDenied(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	passed := func(t *testing.T) *rig {
		t.Helper()
		r := newRig(t)
		r.startedRun()
		r.finishRun(allPass())
		r.wantState("passed")
		if q := r.qualReason(); !q.Passed {
			t.Fatalf("qualification = %+v, want it qualified before the rewrite", q)
		}
		return r
	}
	cases := []struct {
		name string
		do   func(r *rig)
	}{
		{"a replan with every plan revision of the row rewritten", func(r *rig) {
			r.plans.edit(func(v *intake.PlanView) { v.Revision, v.Committed.PlanRevision = "plan-r2", "plan-r2" })
			r.editRow("f:"+r.issue.NodeID, func(m map[string]any) {
				m["passed_plan_revision"] = "plan-r2"
				objectOf(t, m, "current")["plan_revision"] = "plan-r2"
			})
		}},
		{"a commit added to the merge set", func(r *rig) {
			r.editRow("f:"+r.issue.NodeID, func(m map[string]any) {
				cur := objectOf(t, m, "current")
				contains, _ := cur["contains"].([]any)
				cur["contains"] = append(contains, sha4)
			})
		}},
		{"a sequence that is not the row's", func(r *rig) {
			r.editRow("f:"+r.issue.NodeID, func(m map[string]any) { objectOf(t, m, "current")["seq"] = 9 })
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := passed(t)
			tc.do(r)
			q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
			if !errors.Is(err, acceptance.ErrCorrupt) || q.Passed {
				t.Fatalf("qualification = %+v, %v; want ErrCorrupt", q, err)
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("the error carries private text: %v", err)
			}
		})
	}
}

func TestQualification_RewrittenSuiteNumberIsCorrupt(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	if q := r.qualReason(); !q.Passed {
		t.Fatalf("qualification = %+v, want it qualified before the rewrite", q)
	}
	r.editRow("f:"+r.issue.NodeID, func(m map[string]any) { objectOf(t, m, "current")["suite_number"] = 9 })
	q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number)
	if !errors.Is(err, acceptance.ErrCorrupt) || q.Passed {
		t.Fatalf("qualification = %+v, %v; want ErrCorrupt", q, err)
	}
}

func TestQualification_LiveEditWithdrawsPass(t *testing.T) { // SEC-10, INT-9
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(allPass())
	if q := r.qualReason(); !q.Passed {
		t.Fatalf("qualification = %+v", q)
	}
	// The plan view is stale: only the live intent knows an edit awaits approval.
	r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
	if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualIntentChanged {
		t.Errorf("a pending edit: %+v", q)
	}
	r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
	if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualIntentChanged {
		t.Errorf("another approved revision: %+v", q)
	}
	r.intents.set(holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{"persist", "toggle"}})
	if q := r.qualReason(); !q.Passed || q.Reason != acceptance.QualQualified {
		t.Errorf("the edit restored: %+v", q)
	}
	r.intents.mu.Lock()
	r.intents.err = errors.New("intake is down")
	r.intents.mu.Unlock()
	if q, err := r.svc.Qualification(t.Context(), r.repo, r.issue.Number); err == nil || q.Passed {
		t.Errorf("an unreadable live intent qualified: %+v, %v", q, err)
	}
}

func TestQualification_PlaceMismatchIsNoPlan(t *testing.T) { // SEC-10
	t.Parallel()
	t.Run("the forge answers at another place", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.finishRun(allPass())
		r.fg.redirect(func(i *forge.Issue, _ *error) { i.Repo, i.Number = "other/place", 99 })
		if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualNoPlan {
			t.Errorf("qualification = %+v", q)
		}
	})
	t.Run("the plan names another place", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.finishRun(allPass())
		before := len(r.merges.repos)
		r.plans.edit(func(v *intake.PlanView) { v.Number++ })
		if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualNoPlan {
			t.Errorf("qualification = %+v", q)
		}
		r.plans.edit(func(v *intake.PlanView) { v.Number--; v.Repo = "other/place" })
		if q := r.qualReason(); q.Passed || q.Reason != acceptance.QualNoPlan {
			t.Errorf("qualification = %+v", q)
		}
		if len(r.merges.repos) != before {
			t.Error("merges were read for a plan that names another place")
		}
	})
}

// ---- step 5: transfers ----

func TestTransfer_ResetsAcceptanceRoundTrip(t *testing.T) { // SEC-10, NFR-5, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.failAndRepair()
	old := r.row()
	if old.Repairs != 1 || old.Seq != 1 || old.WaitReason != "awaiting-repair" {
		t.Fatalf("row = %+v", old)
	}
	fid := "f:" + r.issue.NodeID
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	m := moved.Number

	// Intake's plan still names the old place: the re-read at the new one parks.
	before, _ := r.rowRaw(fid)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	if after, _ := r.rowRaw(fid); !bytes.Equal(after.Payload, before.Payload) || after.Version != before.Version {
		t.Fatalf("the row changed while intake's plan named the old place:\n%s\n%s", before.Payload, after.Payload)
	}
	if !slices.Contains(r.openSetOf(b), m) {
		t.Errorf("open set of %s = %v, want %d parked in it", b, r.openSetOf(b), m)
	}
	if n := len(r.transferredRecords()); n != 0 {
		t.Fatalf("%d transferred records before the plan moved", n)
	}

	// The plan moves (not ready yet): the reset happens once.
	r.movePlan(b, m)
	r.mustRereadAt(b, m)
	r.mustRereadAt(b, m)
	recs := r.transferredRecords()
	if len(recs) != 1 {
		t.Fatalf("%d transferred records, want exactly one", len(recs))
	}
	if recs[0]["from_repo"] != string(r.repo) || recs[0]["from_issue"] != strconv.Itoa(r.issue.Number) || recs[0]["prior_state"] != "repairing" || recs[0]["prior_wait_reason"] != old.WaitReason || recs[0]["repairs_dropped"] != "1" {
		t.Errorf("attrs = %v", recs[0])
	}
	var row struct {
		Repo  string `json:"repo"`
		Issue int    `json:"issue"`
		State string `json:"state"`
		Seq   int    `json:"seq"`
		Rep   int    `json:"repairs"`
	}
	if err := json.Unmarshal([]byte(r.rawPayload(fid)), &row); err != nil {
		t.Fatal(err)
	}
	if row.Repo != string(b) || row.Issue != m || row.State != "waiting" || row.Seq != old.Seq || row.Rep != 0 {
		t.Errorf("row = %+v, want waiting at %s#%d with seq %d", row, b, m, old.Seq)
	}
	if q := r.qualAt(b, m); q.Passed || q.Reason != acceptance.QualNotPassed {
		t.Errorf("qualification = %+v, want not-passed", q)
	}

	// And back to the first repository under a new number.
	back := r.transfer(b, m, r.repo)
	r.movePlan(r.repo, back.Number)
	r.mustRereadAt(r.repo, back.Number)
	r.mustRereadAt(r.repo, back.Number)
	if n := len(r.transferredRecords()); n != 2 {
		t.Fatalf("%d transferred records after the round trip, want 2", n)
	}
	if err := json.Unmarshal([]byte(r.rawPayload(fid)), &row); err != nil {
		t.Fatal(err)
	}
	if row.Repo != string(r.repo) || row.Issue != back.Number || row.Seq < old.Seq || row.State != "waiting" {
		t.Errorf("row = %+v", row)
	}
	// The sequence only goes up, so the next run's ID can never repeat an earlier one.
	if row.Seq != old.Seq {
		t.Errorf("seq = %d, want it kept at %d", row.Seq, old.Seq)
	}
}

func TestTransfer_StaleViewNoFalseBlock(t *testing.T) { // SEC-10, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	// Repo B has a pull request numbered like an old binding, merged without a pass.
	r.merges.mu.Lock()
	r.merges.by[101] = verify.MergeRecord{Commit: sha1, At: r.now(), HadPass: false}
	asked := len(r.merges.repos)
	r.merges.mu.Unlock()
	pages := len(r.pager.all())
	fid := "f:" + r.issue.NodeID
	before, _ := r.rowRaw(fid)
	r.mustRereadAt(b, moved.Number) // the plan still names the old place
	after, _ := r.rowRaw(fid)
	if !bytes.Equal(after.Payload, before.Payload) || after.Version != before.Version {
		t.Errorf("the row changed:\n%s\n%s", before.Payload, after.Payload)
	}
	if n := len(r.pager.all()); n != pages {
		t.Errorf("%d pages, want none", n-pages)
	}
	r.merges.mu.Lock()
	for _, repo := range r.merges.repos[asked:] {
		if repo == b {
			t.Errorf("verify's merges were read for %s while the plan named another place", b)
		}
	}
	r.merges.mu.Unlock()
}

func TestTransfer_OldPlaceRereadDrops(t *testing.T) { // SEC-10
	t.Parallel()
	fid := "f:"
	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.transfer(r.repo, r.issue.Number, r.otherRepo())
		before, _ := r.rowRaw(fid + r.issue.NodeID)
		r.mustReread()
		if slices.Contains(r.openSetOf(r.repo), r.issue.Number) {
			t.Errorf("open set = %v, want the old number dropped", r.openSetOf(r.repo))
		}
		if after, _ := r.rowRaw(fid + r.issue.NodeID); after.Version != before.Version {
			t.Error("the feature row was written")
		}
	})
	t.Run("the forge answers at the new place", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		before, _ := r.rowRaw(fid + r.issue.NodeID)
		r.fg.redirect(func(i *forge.Issue, _ *error) { i.Repo, i.Number = "other/place", 5 })
		r.mustReread()
		if slices.Contains(r.openSetOf(r.repo), r.issue.Number) {
			t.Errorf("open set = %v, want the number dropped", r.openSetOf(r.repo))
		}
		if after, _ := r.rowRaw(fid + r.issue.NodeID); after.Version != before.Version {
			t.Error("the feature row was written")
		}
	})
	t.Run("a stale forge after the reset", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		b := r.otherRepo()
		orig := r.issue
		moved := r.transfer(r.repo, r.issue.Number, b)
		r.movePlan(b, moved.Number)
		r.mustRereadAt(b, moved.Number)
		before, _ := r.rowRaw(fid + r.issue.NodeID)
		records := len(r.acceptanceAudit(""))
		r.fg.redirect(func(i *forge.Issue, err *error) { *i, *err = orig, nil })
		r.mustReread()
		after, _ := r.rowRaw(fid + r.issue.NodeID)
		if !bytes.Equal(after.Payload, before.Payload) || after.Version != before.Version {
			t.Errorf("a stale re-read changed the row:\n%s\n%s", before.Payload, after.Payload)
		}
		if n := len(r.acceptanceAudit("")); n != records {
			t.Errorf("%d new audit records from a stale re-read", n-records)
		}
	})
}

func TestTransfer_LedgerPerPlace(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	bLedger := acceptance.LedgerRowID(r.issue.NodeID, b, moved.Number)
	if _, ok := r.rowRaw(bLedger); ok {
		t.Fatal("the new place inherited a ledger")
	}
	// A late observation for the old place lands in the old place's ledger only.
	r.observe(55, "x", sha4, false)
	if _, ok := r.rowRaw(bLedger); ok {
		t.Error("a late merge for the old place wrote the new place's ledger")
	}
	if !strings.Contains(r.rawPayload(acceptance.LedgerRowID(r.issue.NodeID, r.repo, r.issue.Number)), sha4) {
		t.Error("the old place's ledger lost the merge")
	}
	r.mustRereadAt(b, moved.Number)
	if v := r.row(); v.State != "waiting" || len(r.pager.all()) != 0 {
		t.Errorf("state = %q with %d pages, want a waiting feature that was not blocked", v.State, len(r.pager.all()))
	}
}

// dedupPager records a page once per key, as a pager idempotent by key does.
type dedupPager struct {
	mu    sync.Mutex
	pages []acceptance.Page
}

func (p *dedupPager) Page(_ context.Context, pg acceptance.Page) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, x := range p.pages {
		if x.Key == pg.Key {
			return nil
		}
	}
	p.pages = append(p.pages, pg)
	return nil
}

func (p *dedupPager) all() []acceptance.Page {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pages)
}

func TestTransfer_OffenderCarriedPerRepo(t *testing.T) { // SEC-10, PIP-3
	t.Parallel()
	pager := &dedupPager{}
	r := newRigWith(t, func(d *acceptance.Deps) { d.Pager = pager })
	r.startedRun()
	r.observe(12, "x", sha4, false)
	r.mustReread()
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("row = %+v", v)
	}
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	v := r.row()
	if v.State != "waiting" || v.Repairs != 0 {
		t.Fatalf("at the new place: %+v, want waiting with no repairs", v)
	}
	// A Verify-less #12 in the new repository blocks too.
	err := r.svc.MergeObserved(t.Context(), b, verify.MergeObservation{
		Merge:   forge.ObservedMerge{Repo: b, PR: 12, MergedCommit: sha4, At: r.now()},
		Feature: r.issue.NodeID, FeatureNumber: moved.Number, PlanPR: "x", HadPass: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.mustRereadAt(b, moved.Number)
	if v = r.row(); v.State != "blocked" {
		t.Fatalf("at the new place with its own offender: %+v", v)
	}
	pages := pager.all()
	if len(pages) != 2 || pages[0].Key == pages[1].Key {
		t.Fatalf("pages = %+v, want two distinct pages", pages)
	}
	cs, err := r.fg.ListComments(t.Context(), b, moved.Number)
	if err != nil {
		t.Fatal(err)
	}
	marker := "<!-- lightsout:acceptance:" + r.issue.NodeID + "@" + string(b) + "#"
	found := false
	for _, c := range cs {
		found = found || strings.HasPrefix(c.Body, marker) && strings.Contains(c.Body, "merged without a published Verify pass")
	}
	if !found {
		t.Error("no merged-without-pass receipt at the new place")
	}

	// Back to the first repository under a new number: its own #12 is carried and blocks.
	back := r.transfer(b, moved.Number, r.repo)
	r.movePlan(r.repo, back.Number)
	r.mustRereadAt(r.repo, back.Number)
	r.mustRereadAt(r.repo, back.Number)
	if v = r.row(); v.State != "blocked" || v.WaitReason != "merged-without-pass" {
		t.Fatalf("back at the first place: %+v", v)
	}
	var returned []string
	for _, g := range r.transferredReceipts(r.issue.NodeID, r.repo, back.Number) {
		if strings.HasSuffix(strings.SplitN(g, "\n", 2)[0], ":transferred -->") {
			returned = append(returned, g)
		}
	}
	if len(returned) != 1 {
		t.Fatalf("%d transferred receipts on the return, want one", len(returned))
	}
	mustContain(t, "the return receipt", returned[0], "The feature stays blocked here because a pull request merged in this repository without a published Verify pass.")
	mustNotContain(t, "the return receipt", returned[0], "starts over")
	mustNotContain(t, "the return receipt", returned[0], "starts again")
	recs := r.transferredRecords()
	if len(recs) != 2 || !strings.Contains(recs[1]["offenders_carried"], string(r.repo)+"#12") {
		t.Errorf("transferred records = %v", recs)
	}
	var labels []string
	is, err := r.fg.GetIssue(t.Context(), r.repo, back.Number)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range is.Labels {
		if strings.HasPrefix(l, "lightsout:acceptance-") {
			labels = append(labels, l)
		}
	}
	if len(labels) != 1 || labels[0] != "lightsout:acceptance-blocked" {
		t.Errorf("labels = %v", labels)
	}
}

func TestTransfer_CarriedOverflowBlocks(t *testing.T) { // SEC-10, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.editRow("f:"+r.issue.NodeID, func(m map[string]any) {
		var prs []any
		for i := range 65 {
			prs = append(prs, 1000+i)
		}
		m["offenders"] = prs
	})
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	v := r.row()
	if v.State != "blocked" || v.WaitReason != "merge-ledger-full" {
		t.Errorf("row = %+v, want blocked with merge-ledger-full", v)
	}
	if !strings.Contains(r.rawPayload("f:"+r.issue.NodeID), `"carried_overflow":true`) {
		t.Error("the overflow was not recorded")
	}
}

func TestLedgerRowID_WithinKeyLimit(t *testing.T) { // NFR-5
	t.Parallel()
	id := acceptance.LedgerRowID(strings.Repeat("n", 64), forge.RepoID(strings.Repeat("o", 39)+"/"+strings.Repeat("r", 100)), 123456789)
	if len(id) > store.MaxKeyBytes {
		t.Errorf("a ledger ID of %d bytes exceeds the %d-byte key limit", len(id), store.MaxKeyBytes)
	}
}

// ---- step 6: a pass is observed once, and only while it stands ----

func TestPassed_PlanNotReadyObservedLater(t *testing.T) { // PIP-3
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = "plan-r0" }) // not handed off
	r.finishRun(allPass())
	v := r.wantState("passed")
	if v.WaitReason != "plan-not-ready" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
	if n := len(obs.calls()); n != 0 {
		t.Fatalf("observed %d times while the plan was not ready", n)
	}
	if !slices.Contains(r.openSet(), r.issue.Number) {
		t.Fatalf("open set = %v, want the feature kept on the poll", r.openSet())
	}
	comments := r.fg.comments.Load()
	r.mustReread()
	if r.fg.comments.Load() != comments {
		t.Error("a wait receipt was posted")
	}
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = planR1 })
	r.mustReread()
	if n := len(obs.calls()); n != 1 {
		t.Fatalf("observed %d times once the plan was ready, want 1", n)
	}
	if slices.Contains(r.openSet(), r.issue.Number) {
		t.Errorf("open set = %v, want the feature removed", r.openSet())
	}
	if v = r.wantState("passed"); v.WaitReason != "" {
		t.Errorf("wait reason = %q", v.WaitReason)
	}
}

func TestPassed_IntentWithdrawnThenApproved(t *testing.T) { // PIP-3
	t.Parallel()
	t.Run("the plan has no intent", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.plans.edit(func(v *intake.PlanView) { v.Intent = nil })
		r.finishRun(allPass())
		if v := r.wantState("passed"); v.WaitReason != "intent-not-approved" {
			t.Errorf("wait reason = %q", v.WaitReason)
		}
		if n := len(obs.calls()); n != 0 || !slices.Contains(r.openSet(), r.issue.Number) {
			t.Fatalf("%d observations, open set %v", n, r.openSet())
		}
		r.plans.edit(func(v *intake.PlanView) {
			v.Intent = &intake.ApprovedIntent{Revision: intentV1, Scenarios: goodScenarios()}
		})
		r.mustReread()
		if n := len(obs.calls()); n != 1 {
			t.Errorf("observed %d times after the intent returned", n)
		}
	})
	t.Run("the live intent has an edit pending", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.driver.script(allPass())
		if err := r.runLatest(); err != nil {
			t.Fatal(err)
		}
		r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		if v := r.wantState("passed"); v.WaitReason != "intent-not-approved" {
			t.Errorf("wait reason = %q", v.WaitReason)
		}
		if n := len(obs.calls()); n != 0 || !slices.Contains(r.openSet(), r.issue.Number) {
			t.Fatalf("%d observations, open set %v", n, r.openSet())
		}
		r.intents.set(holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		if n := len(obs.calls()); n != 1 {
			t.Errorf("observed %d times after the approval", n)
		}
	})
}

func TestPassed_ObservedOncePerRun(t *testing.T) { // PIP-3
	t.Parallel()
	r, obs := observedRig(t)
	r.startedRun()
	r.finishRun(allPass())
	if n := len(obs.calls()); n != 1 {
		t.Fatalf("observed %d times", n)
	}
	run := r.row().Current.RunID
	if !strings.Contains(r.rawPayload("f:"+r.issue.NodeID), `"observed_run":"`+run+`"`) {
		t.Error("the observed run was not recorded")
	}
	// The plan flickers not-ready and ready again: the run is not observed again.
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = "plan-r0" })
	r.mustReread()
	r.plans.edit(func(v *intake.PlanView) { v.Committed.PlanRevision = planR1 })
	r.mustReread()
	r.mustReread()
	if n := len(obs.calls()); n != 1 {
		t.Errorf("observed %d times, want once per run", n)
	}
}

// ---- WI-24d round 1: transfers and the old place's ledger ----

// backAtFirst transfers the feature from b back to the first repository, moves the plan there and re-reads it twice:
// the first commits the reset, the second posts the receipt and decides.
func (r *rig) backAtFirst(b forge.RepoID, m int) forge.Issue {
	r.t.Helper()
	back := r.transfer(b, m, r.repo)
	r.movePlan(r.repo, back.Number)
	r.mustRereadAt(r.repo, back.Number)
	r.mustRereadAt(r.repo, back.Number)
	return back
}

func TestTransfer_UnfoldedLedgerOffenderCarried(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.observe(55, "x", sha4, false) // in the A ledger, never folded: no re-read follows
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	if raw := r.rawPayload("f:" + r.issue.NodeID); !strings.Contains(raw, `"pr":55`) || !strings.Contains(raw, string(r.repo)) {
		t.Fatalf("row = %s, want the unfolded offender carried", raw)
	}
	back := r.backAtFirst(b, moved.Number)
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("row = %+v, want blocked merged-without-pass", v)
	}
	if q := r.qualAt(r.repo, back.Number); q.Passed {
		t.Errorf("qualification = %+v, want not passed", q)
	}
}

func TestTransfer_ClosedIssueOffenderCarried(t *testing.T) { // PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	if err := r.fg.SetIssueState(t.Context(), r.repo, r.issue.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.mustReread()
	r.observe(55, "x", sha4, false)
	r.mustReread() // closed: nothing is folded
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	if err := r.fg.SetIssueState(t.Context(), b, moved.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	back := r.backAtFirst(b, moved.Number)
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("row = %+v, want blocked merged-without-pass", v)
	}
	if q := r.qualAt(r.repo, back.Number); q.Passed {
		t.Errorf("qualification = %+v, want not passed", q)
	}
}

func TestTransfer_OldLedgerOverflowCarried(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	for i := range 65 {
		r.observe(2000+i, "x", sha4, true)
	}
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	r.backAtFirst(b, moved.Number)
	if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
		t.Fatalf("row = %+v, want blocked merge-ledger-full", v)
	}
	if !strings.Contains(r.rawPayload("f:"+r.issue.NodeID), `"carried_overflow":true`) {
		t.Error("the overflow was not carried")
	}
}

func TestMergeObserved_AfterResetCarried(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	a, n := r.repo, r.issue.Number
	b := r.otherRepo()
	moved := r.transfer(a, n, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	late := func(pr int, commit string, hadPass bool) {
		t.Helper()
		err := r.svc.MergeObserved(t.Context(), a, verify.MergeObservation{
			Merge:   forge.ObservedMerge{Repo: a, PR: pr, MergedCommit: commit, At: r.now()},
			Feature: r.issue.NodeID, FeatureNumber: n, PlanPR: "x", HadPass: hadPass,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	late(56, sha3, true)
	if raw := r.rawPayload("f:" + r.issue.NodeID); strings.Contains(raw, `"pr":56`) {
		t.Errorf("row = %s, a merge with a pass was carried", raw)
	}
	late(55, sha4, false)
	if raw := r.rawPayload("f:" + r.issue.NodeID); !strings.Contains(raw, `"pr":55`) {
		t.Fatalf("row = %s, want the late merge carried", raw)
	}
	r.backAtFirst(b, moved.Number)
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("row = %+v, want blocked merged-without-pass", v)
	}
}

func TestPassed_ObservedThenIntentWithdrawn(t *testing.T) { // PIP-3, INT-9
	t.Parallel()
	for _, tc := range []struct {
		name     string
		withdraw func(r *rig)
		restore  func(r *rig)
	}{
		{
			"view without an intent",
			func(r *rig) { r.plans.edit(func(v *intake.PlanView) { v.Intent = nil }) },
			func(r *rig) {
				r.plans.edit(func(v *intake.PlanView) {
					v.Intent = &intake.ApprovedIntent{Revision: intentV1, Scenarios: goodScenarios()}
				})
			},
		},
		{
			"live intent pending",
			func(r *rig) {
				r.intents.set(holdout.IntentState{Approved: intentV1, Pending: true, ScenarioIDs: []string{"persist", "toggle"}})
			},
			func(r *rig) {
				r.intents.set(holdout.IntentState{Approved: intentV1, ScenarioIDs: []string{"persist", "toggle"}})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, obs := observedRig(t)
			r.startedRun()
			r.finishRun(allPass())
			if n := len(obs.calls()); n != 1 || slices.Contains(r.openSet(), r.issue.Number) {
				t.Fatalf("observations %d, open set %v; want 1 and the feature out of it", n, r.openSet())
			}
			tc.withdraw(r)
			r.mustReread()
			if !slices.Contains(r.openSet(), r.issue.Number) {
				t.Errorf("open set = %v, want the feature kept on the poll", r.openSet())
			}
			if v := r.row(); v.WaitReason != "intent-not-approved" {
				t.Errorf("wait reason = %q", v.WaitReason)
			}
			if n := len(obs.calls()); n != 1 {
				t.Fatalf("observed %d times", n)
			}
			tc.restore(r)
			r.mustReread()
			if n := len(obs.calls()); n != 1 {
				t.Errorf("observed %d times after the same revision came back, want 1", n)
			}
			if slices.Contains(r.openSet(), r.issue.Number) {
				t.Errorf("open set = %v, want the feature out of it", r.openSet())
			}
			if v := r.row(); v.WaitReason != "" {
				t.Errorf("wait reason = %q, want it cleared", v.WaitReason)
			}
		})
	}
	t.Run("a new revision resets", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.finishRun(allPass())
		r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
		rev2 := r.approve(r.bundle(r.rev, "intent-2", nil))
		r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
		r.cands.set(candidateOf(sha4), nil)
		r.mustReread()
		if r.auditBasis("intent-changed") != 1 {
			t.Errorf("no intent-changed reset")
		}
		v := r.wantState("running")
		if v.Current.Record.IntentRevision != "intent-2" || v.Current.Record.SuiteRevision != string(rev2) {
			t.Errorf("run = %+v, want a new run for intent-2", v.Current)
		}
		if n := len(obs.calls()); n != 1 {
			t.Errorf("observed %d times", n)
		}
	})
}

func TestPassed_LiveIntentDenials(t *testing.T) { // SEC-10, INT-9
	t.Parallel()
	t.Run("live approved revision differs from the view", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.driver.script(allPass())
		if err := r.runLatest(); err != nil {
			t.Fatal(err)
		}
		r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
		r.mustReread()
		if n := len(obs.calls()); n != 0 {
			t.Fatalf("observed %d times", n)
		}
		if !slices.Contains(r.openSet(), r.issue.Number) {
			t.Errorf("open set = %v, want the feature kept on the poll", r.openSet())
		}
		if v := r.row(); v.WaitReason != "intent-not-approved" {
			t.Errorf("wait reason = %q", v.WaitReason)
		}
	})
	t.Run("live intent unreadable", func(t *testing.T) {
		t.Parallel()
		r, obs := observedRig(t)
		r.startedRun()
		r.driver.script(allPass())
		if err := r.runLatest(); err != nil {
			t.Fatal(err)
		}
		before := r.rawPayload("f:" + r.issue.NodeID)
		r.intents.mu.Lock()
		r.intents.err = errors.New("intent store down")
		r.intents.mu.Unlock()
		if err := r.reread(); err == nil {
			t.Fatal("the re-read succeeded without the live intent")
		}
		if n := len(obs.calls()); n != 0 {
			t.Errorf("observed %d times", n)
		}
		if after := r.rawPayload("f:" + r.issue.NodeID); after != before {
			t.Errorf("row changed:\n%s\n%s", before, after)
		}
		if strings.Contains(r.rawPayload("f:"+r.issue.NodeID), `"observed_run":"`+r.row().Current.RunID) {
			t.Error("the run was recorded as observed")
		}
	})
}

func TestQualification_ForeignRowBeforeReset(t *testing.T) { // SEC-10
	t.Parallel()
	r, _ := observedRig(t)
	r.startedRun()
	r.finishRun(allPass())
	r.wantState("passed")
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.movePlan(b, moved.Number)
	id := "f:" + r.issue.NodeID
	before := r.rawPayload(id)
	q, err := r.svc.Qualification(t.Context(), b, moved.Number)
	if err != nil {
		t.Fatal(err)
	}
	if q.Passed || q.Reason != acceptance.QualNotPassed {
		t.Errorf("qualification = %+v, want not-passed", q)
	}
	if after := r.rawPayload(id); after != before {
		t.Errorf("the feature row changed:\n%s\n%s", before, after)
	}
}

// ---- WI-24d round 2: every unpassed merge is recorded on the feature row ----

func (r *rig) lateMerge(repo forge.RepoID, number, pr int, commit string, hadPass bool) {
	r.t.Helper()
	err := r.svc.MergeObserved(r.t.Context(), repo, verify.MergeObservation{
		Merge:   forge.ObservedMerge{Repo: repo, PR: pr, MergedCommit: commit, At: r.now()},
		Feature: r.issue.NodeID, FeatureNumber: number, PlanPR: "x", HadPass: hadPass,
	})
	if err != nil {
		r.t.Fatalf("MergeObserved: %v", err)
	}
}

func TestTransfer_NoRowAtOldPlaceOffenderCarried(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	r := newRig(t)
	id := "f:" + r.issue.NodeID
	if _, ok := r.rowRaw(id); ok {
		t.Fatal("rig wrote a feature row already")
	}
	r.observe(55, "x", sha4, false)
	raw := r.rawPayload(id)
	if !strings.Contains(raw, `"pr":55`) || !strings.Contains(raw, string(r.repo)) {
		t.Fatalf("row = %s, want the unpassed merge recorded on a new row", raw)
	}
	b := r.otherRepo()
	moved := r.transfer(r.repo, r.issue.Number, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	if raw := r.rawPayload(id); !strings.Contains(raw, `"pr":55`) {
		t.Fatalf("row = %s, want the offender kept by the reset", raw)
	}
	back := r.backAtFirst(b, moved.Number)
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("row = %+v, want blocked merged-without-pass", v)
	}
	if q := r.qualAt(r.repo, back.Number); q.Passed {
		t.Errorf("qualification = %+v, want not passed", q)
	}
}

func TestTransfer_MergeDuringResetCarried(t *testing.T) { // PIP-3, SEC-10, NFR-5
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	a, n := r.repo, r.issue.Number
	b := r.otherRepo()
	moved := r.transfer(a, n, b)
	r.movePlan(b, moved.Number)
	fn, err := r.svc.RereadAcceptance(t.Context(), b, moved.Number)
	if err != nil {
		t.Fatal(err)
	}
	r.lateMerge(a, n, 55, sha4, false)
	if err := r.apply(fn); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("finish = %v, want store.ErrConflict", err)
	}
	r.mustRereadAt(b, moved.Number)
	if raw := r.rawPayload("f:" + r.issue.NodeID); !strings.Contains(raw, `"pr":55`) {
		t.Fatalf("row = %s, want the merge carried", raw)
	}
	r.backAtFirst(b, moved.Number)
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("row = %+v, want blocked merged-without-pass", v)
	}
}

func TestTransfer_OverflowWithoutRowOrDuringResetCarried(t *testing.T) { // PIP-3, SEC-10, NFR-5
	t.Parallel()
	t.Run("no row", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		for i := range 65 {
			r.observe(2000+i, "x", sha4, true)
		}
		if raw := r.rawPayload("f:" + r.issue.NodeID); !strings.Contains(raw, `"carried_overflow":true`) {
			t.Fatalf("row = %s, want the overflow recorded", raw)
		}
		b := r.otherRepo()
		moved := r.transfer(r.repo, r.issue.Number, b)
		r.movePlan(b, moved.Number)
		r.mustRereadAt(b, moved.Number)
		r.backAtFirst(b, moved.Number)
		if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
			t.Fatalf("row = %+v, want blocked merge-ledger-full", v)
		}
	})
	t.Run("during reset", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		for i := range 62 {
			r.observe(2000+i, "x", sha4, true)
		}
		b := r.otherRepo()
		moved := r.transfer(r.repo, r.issue.Number, b)
		r.movePlan(b, moved.Number)
		fn, err := r.svc.RereadAcceptance(t.Context(), b, moved.Number)
		if err != nil {
			t.Fatal(err)
		}
		r.lateMerge(r.repo, r.issue.Number, 3000, sha3, true) // the 65th entry overflows
		if err := r.apply(fn); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("finish = %v, want store.ErrConflict", err)
		}
		r.mustRereadAt(b, moved.Number)
		r.backAtFirst(b, moved.Number)
		if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
			t.Fatalf("row = %+v, want blocked merge-ledger-full", v)
		}
	})
}

func TestMergeObserved_WithPassLeavesFeatureRow(t *testing.T) { // PIP-3, NFR-5
	t.Parallel()
	r := newRig(t)
	id := "f:" + r.issue.NodeID
	r.observe(56, "x", sha3, true)
	if _, ok := r.rowRaw(id); ok {
		t.Fatal("a merge with a pass created the feature row")
	}
	r.startedRun()
	before := r.rawPayload(id)
	r.observe(57, "x", sha4, true)
	if after := r.rawPayload(id); after != before {
		t.Errorf("row changed by a merge with a pass:\n%s\n%s", before, after)
	}
}

// ---- WI-24d round 3: denial tests for the place guard, the carried facts and the wake ----

// wantedAt is how many times the acceptance subject of a place was asked for a re-read.
func (r *rig) wantedAt(repo forge.RepoID, number int) int64 {
	r.t.Helper()
	var n int64
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		s, gerr := tx.GetSubject(ctx, loop.AcceptanceSubject(forgeName, repo, number))
		if errors.Is(gerr, store.ErrNotFound) {
			return nil
		}
		n = s.Wanted
		return gerr
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

// mergedWithoutPass makes the fake merges answer that these pull requests merged without a Verify pass.
func (r *rig) mergedWithoutPass(prs ...int) {
	r.t.Helper()
	r.merges.mu.Lock()
	defer r.merges.mu.Unlock()
	for _, pr := range prs {
		r.merges.by[pr] = verify.MergeRecord{Commit: sha1, At: r.now(), HadPass: false}
	}
}

func (r *rig) askedRepos() []forge.RepoID {
	r.merges.mu.Lock()
	defer r.merges.mu.Unlock()
	return slices.Clone(r.merges.repos)
}

func TestRereadAcceptance_PlanNamesAnotherPlaceParks(t *testing.T) { // SEC-10, PIP-3
	t.Parallel()
	t.Run("no feature row", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		b := r.otherRepo()
		moved := r.transfer(r.repo, r.issue.Number, b)
		// Intake's plan still names the old place; the binding numbers are merged without a pass in B.
		r.mergedWithoutPass(101, 102)
		r.mustRereadAt(b, moved.Number)
		if _, ok := r.rowRaw("f:" + r.issue.NodeID); ok {
			t.Error("a feature row was written")
		}
		if n := len(r.pager.all()); n != 0 {
			t.Errorf("%d pages, want none", n)
		}
		cs, err := r.fg.ListComments(t.Context(), b, moved.Number)
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != 0 {
			t.Errorf("%d comments at %s, want none", len(cs), b)
		}
		is, err := r.fg.GetIssue(t.Context(), b, moved.Number)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range is.Labels {
			if strings.HasPrefix(l, "lightsout:acceptance-") {
				t.Errorf("label %s was set", l)
			}
		}
		if !slices.Contains(r.openSetOf(b), moved.Number) {
			t.Errorf("open set of %s = %v, want %d parked in it", b, r.openSetOf(b), moved.Number)
		}
		if slices.Contains(r.askedRepos(), b) {
			t.Errorf("MergedPullRequest was called for %s", b)
		}
	})
	t.Run("stale forge", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		b := r.otherRepo()
		r.movePlan(b, 7)
		r.mergedWithoutPass(101, 102)
		before := r.rawPayload("f:" + r.issue.NodeID)
		asked := len(r.askedRepos())
		r.mustReread()
		if after := r.rawPayload("f:" + r.issue.NodeID); after != before {
			t.Errorf("the row changed:\n%s\n%s", before, after)
		}
		if v := r.row(); v.State == "blocked" {
			t.Errorf("row = %+v, want it not blocked", v)
		}
		if n := len(r.pager.all()); n != 0 {
			t.Errorf("%d pages, want none", n)
		}
		if !slices.Contains(r.openSet(), r.issue.Number) {
			t.Errorf("open set = %v, want the feature kept", r.openSet())
		}
		if n := len(r.askedRepos()); n != asked {
			t.Errorf("merges were read %d times for a plan that names another place", n-asked)
		}
	})
}

func TestQualification_CarriedDenials(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	passed := func(t *testing.T) *rig {
		t.Helper()
		r, _ := observedRig(t)
		r.startedRun()
		r.finishRun(allPass())
		if q := r.qualAt(r.repo, r.issue.Number); !q.Passed {
			t.Fatalf("qualification = %+v, want it qualified before the edit", q)
		}
		return r
	}
	t.Run("carried overflow", func(t *testing.T) {
		t.Parallel()
		r := passed(t)
		r.editRow("f:"+r.issue.NodeID, func(m map[string]any) { m["carried_overflow"] = true })
		if q := r.qualAt(r.repo, r.issue.Number); q.Passed || q.Reason != acceptance.QualNotPassed {
			t.Errorf("qualification = %+v, want not-passed", q)
		}
	})
	t.Run("carried offender in this repository", func(t *testing.T) {
		t.Parallel()
		r := passed(t)
		r.editRow("f:"+r.issue.NodeID, func(m map[string]any) {
			m["carried"] = []any{map[string]any{"repo": string(r.repo), "pr": 55}}
		})
		if q := r.qualAt(r.repo, r.issue.Number); q.Passed || q.Reason != acceptance.QualUnverifiedMerge {
			t.Errorf("qualification = %+v, want unverified-merge", q)
		}
	})
	t.Run("carried offender of another repository is not this one's", func(t *testing.T) {
		t.Parallel()
		r := passed(t)
		other := r.otherRepo()
		r.editRow("f:"+r.issue.NodeID, func(m map[string]any) {
			m["carried"] = []any{map[string]any{"repo": string(other), "pr": 55}}
		})
		if q := r.qualAt(r.repo, r.issue.Number); !q.Passed {
			t.Errorf("qualification = %+v, want it still qualified", q)
		}
	})
}

func TestMergeObserved_WakesMovedPlace(t *testing.T) { // P6, PIP-3
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	a, n := r.repo, r.issue.Number
	b := r.otherRepo()
	moved := r.transfer(a, n, b)
	r.movePlan(b, moved.Number)
	r.mustRereadAt(b, moved.Number)
	before := r.wantedAt(b, moved.Number)
	r.lateMerge(a, n, 55, sha4, false)
	if after := r.wantedAt(b, moved.Number); after < before+1 {
		t.Errorf("wanted at %s#%d = %d, was %d; want the moved place woken", b, moved.Number, after, before)
	}
}

func TestTransfer_OldLedgerOnlyCarried(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	t.Run("an offender only the old ledger holds", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.observe(55, "x", sha4, false)
		r.editRow("f:"+r.issue.NodeID, func(m map[string]any) { delete(m, "carried") })
		if strings.Contains(r.rawPayload("f:"+r.issue.NodeID), `"pr":55`) {
			t.Fatal("the row still holds the offender")
		}
		b := r.otherRepo()
		moved := r.transfer(r.repo, r.issue.Number, b)
		r.movePlan(b, moved.Number)
		r.mustRereadAt(b, moved.Number)
		if raw := r.rawPayload("f:" + r.issue.NodeID); !strings.Contains(raw, `"pr":55`) || !strings.Contains(raw, `"repo":"`+string(r.repo)+`"`) {
			t.Fatalf("row = %s, want {%s, 55} carried from the old ledger", raw, r.repo)
		}
		r.backAtFirst(b, moved.Number)
		if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
			t.Fatalf("row = %+v, want blocked merged-without-pass", v)
		}
	})
	t.Run("an overflow only the old ledger holds", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.startedRun()
		r.observe(2000, "x", sha4, true) // creates the old ledger
		lid := acceptance.LedgerRowID(r.issue.NodeID, r.repo, r.issue.Number)
		r.editRow(lid, func(m map[string]any) { m["overflow"] = true })
		if strings.Contains(r.rawPayload("f:"+r.issue.NodeID), `"carried_overflow":true`) {
			t.Fatal("the row already holds the overflow")
		}
		b := r.otherRepo()
		moved := r.transfer(r.repo, r.issue.Number, b)
		r.movePlan(b, moved.Number)
		r.mustRereadAt(b, moved.Number)
		if !strings.Contains(r.rawPayload("f:"+r.issue.NodeID), `"carried_overflow":true`) {
			t.Error("the old ledger's overflow was not carried")
		}
	})
}
