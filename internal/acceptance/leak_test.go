// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/coder"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
)

// TestLeak_FailedAcceptancePublishesNothingPrivate is the leak test (SEC-11): a failing acceptance whose private
// bytes, case IDs, entry names and driver error text all carry a canary, taken through the failure, the repairs and the
// block, leaves the canary nowhere a coder, an issue, an artifact or a log can see it.
func TestLeak_FailedAcceptancePublishesNothingPrivate(t *testing.T) { // SEC-11, PIP-15, AGT-2
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	// Run 1: the driver fails with the canary in its error and a private path in it.
	r.driver.script(driverStep{err: fmt.Errorf("%s: assertion failed in tests/%s_test.go entry-%s-a", canary, canary, canary)})
	if err := r.runLatest(); err == nil || strings.Contains(err.Error(), canary) {
		t.Fatalf("runner error = %v", err)
	}
	r.mustReread()
	r.wantState("repairing")
	// Run 2: scenarios fail with symptoms. Run 3 exhausts the limit and blocks.
	r.repairMerge(103, sha4)
	r.cands.set(candidateOf(sha4), nil)
	r.mustReread()
	r.finishRun(failing("toggle"))
	r.repairMerge(104, strings.Repeat("9", 40))
	r.mustReread()
	r.finishRun(failing("toggle", "persist"))
	r.wantState("blocked")
	// A denied attempt to read the run leaves its own entry in the denial chain.
	if _, err := r.ho.Open(t.Context(), "coder", r.disp.all()[0].RunID, 1); err == nil {
		t.Fatal("a coder opened the suite")
	}
	if len(r.repairs.all()) != 2 || len(r.pager.all()) != 1 {
		t.Fatalf("setup: %d repairs, %d pages", len(r.repairs.all()), len(r.pager.all()))
	}

	surfaces := leakSurfaces(t, r)
	for _, id := range []string{"f:" + r.issue.NodeID, acceptance.LedgerRowID(r.issue.NodeID, r.repo, r.issue.Number), "open:" + string(r.repo)} {
		if _, ok := surfaces["row "+id]; !ok {
			t.Errorf("row %s is missing: the scenario writes it", id)
		}
	}
	if _, ok := surfaces["the run result of "+r.disp.all()[0].RunID]; !ok {
		t.Error("no run result: the scenario writes one")
	}
	wantNoSecrets(t, surfaces)
	// What the coder gets is the closed vocabulary only.
	for _, q := range r.repairs.all() {
		for _, f := range q.Failures {
			if f.ScenarioID != "toggle" && f.ScenarioID != "persist" {
				t.Errorf("feedback names %q", f.ScenarioID)
			}
		}
	}
	res, err := r.ho.RunResult(t.Context(), "scheduler", r.disp.all()[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, sy := range res.Symptoms {
		if !sy.Valid() {
			t.Errorf("symptom %q is outside the vocabulary", sy)
		}
	}
}

// leakSecrets is the private text no surface may carry.
var leakSecrets = []string{canary, "tests/", "fixtures/", "entry-", "priv-", "package t //"}

func wantNoSecrets(t *testing.T, surfaces map[string]string) {
	t.Helper()
	for what, text := range surfaces {
		for _, secret := range leakSecrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s contains %q:\n%s", what, secret, text)
			}
		}
	}
}

// leakSurfaces is everything a coder, an issue, an artifact, a log or the audit chains could show, by name.
func leakSurfaces(t *testing.T, r *rig) map[string]string {
	t.Helper()
	out := map[string]string{"the log": r.logs.String()}
	cs := r.comments()
	for i := range cs {
		out[fmt.Sprintf("comment %d", i)] = cs[i].Body
	}
	i, err := r.fg.GetIssue(t.Context(), r.repo, r.issue.Number)
	if err != nil {
		t.Fatal(err)
	}
	out["the issue"] = fmt.Sprintf("%+v", i)
	for _, sha := range []string{sha1, sha2, sha3, sha4} {
		runs, rerr := r.fg.ListCheckRuns(t.Context(), r.repo, sha)
		if rerr != nil {
			t.Fatal(rerr)
		}
		out["check runs of "+sha] = fmt.Sprintf("%+v", runs)
	}
	ds, ns := r.decisions(), r.denials()
	for i := range ds {
		out[fmt.Sprintf("decision-chain entry %d", i)] = fmt.Sprintf("%+v", &ds[i])
	}
	for i := range ns {
		out[fmt.Sprintf("denial-chain entry %d", i)] = fmt.Sprintf("%+v", &ns[i])
	}
	for _, id := range []string{"f:" + r.issue.NodeID, acceptance.LedgerRowID(r.issue.NodeID, r.repo, r.issue.Number), "open:" + string(r.repo)} {
		if row, ok := r.rowRaw(id); ok {
			out["row "+id] = string(row.Payload)
		}
	}
	js, qs := r.disp.all(), r.repairs.all()
	for i := range js {
		out[fmt.Sprintf("job %d", i)] = fmt.Sprintf("%+v", &js[i])
	}
	for i := range qs {
		out[fmt.Sprintf("repair request %d", i)] = fmt.Sprintf("%+v", &qs[i])
		out[fmt.Sprintf("repair prompt %d", i)] = coder.RepairPrompt(qs[i]) // the text a coder is given (#161)
	}
	for i, p := range r.pager.all() {
		out[fmt.Sprintf("page %d", i)] = fmt.Sprintf("%+v", p)
	}
	seen := map[string]bool{}
	for i := range js {
		if seen[js[i].RunID] {
			continue
		}
		seen[js[i].RunID] = true
		res, err := r.ho.RunResult(t.Context(), "scheduler", js[i].RunID)
		switch {
		case err == nil:
			out["the run result of "+js[i].RunID] = fmt.Sprintf("%+v", res)
		case errors.Is(err, holdout.ErrNotFound):
			out["the run result error of "+js[i].RunID] = err.Error()
		default:
			t.Fatalf("read the run result of %s: %v", js[i].RunID, err)
		}
	}
	return out
}

func wantReceipt(t *testing.T, r *rig, text string) {
	t.Helper()
	cs := r.comments()
	for i := range cs {
		if strings.Contains(cs[i].Body, text) {
			return
		}
	}
	t.Errorf("no receipt contains %q", text)
}

func wantPage(t *testing.T, r *rig, reason string) {
	t.Helper()
	for _, p := range r.pager.all() {
		if p.Reason == reason {
			return
		}
	}
	t.Errorf("no page with reason %q: %+v", reason, r.pager.all())
}

// TestLeak_OtherPathsPublishNothingPrivate takes the paths the main leak test does not reach (a suite correction, a dead
// runner, a merge without a pass, a full ledger and a suite that is not eligible) and scans the same surfaces.
func TestLeak_OtherPathsPublishNothingPrivate(t *testing.T) { // SEC-11, PIP-15, INT-9
	t.Parallel()
	canaryError := driverStep{err: fmt.Errorf("%s: assertion failed in tests/%s_test.go entry-%s-a", canary, canary, canary)}
	for _, tc := range []struct {
		name                  string
		wantRows, wantResults int
		run                   func(t *testing.T, r *rig)
	}{
		{"suite correction", 3, 2, func(t *testing.T, r *rig) {
			t.Helper()
			v := r.startedRun()
			failed := v.Current.RunID
			r.failAndRepair()
			b := r.bundle(r.rev, intentV1, &holdout.Correction{Replaces: r.rev, FailedRun: failed, Reason: "the test was wrong: " + canary})
			b.Files[0].Bytes = append(b.Files[0].Bytes, " corrected "+canary...)
			rev, err := r.ho.Propose(t.Context(), "qe", b)
			if err != nil {
				t.Fatal(err)
			}
			r.review(rev, intentV1)
			r.cands.set(candidateOf(sha4), nil)
			r.mustReread()
			if v = r.wantState("running"); v.Current.Basis != "suite-correction" {
				t.Fatalf("basis = %q", v.Current.Basis)
			}
			r.finishRun(failing("toggle"))
			wantReceipt(t, r, "follows a correction of the private suite")
			if n := len(r.repairs.all()); n != 2 {
				t.Errorf("%d repair requests, want 2", n)
			}
		}},
		{"runner unavailable", 3, 1, func(t *testing.T, r *rig) {
			t.Helper()
			r.startedRun()
			for range 2 {
				r.clock.Advance(61 * time.Minute)
				r.mustReread()
			}
			jobs := r.disp.all()
			rd, err := r.ho.Open(t.Context(), holdout.Credential("runner:"+jobs[2].Assignment), jobs[2].RunID, 3)
			if err != nil {
				t.Fatal(err)
			}
			if len(rd.Paths()) == 0 {
				t.Fatal("the reader is empty")
			}
			for _, p := range rd.Paths() {
				if _, ok := rd.File(p); !ok {
					t.Fatalf("file %s is not readable", p)
				}
			}
			r.clock.Advance(31 * time.Minute)
			r.mustReread()
			r.wantState("blocked")
			wantPage(t, r, acceptance.ReasonRunnerUnavailable)
			wantReceipt(t, r, "No runner reported")
		}},
		{"runner unavailable then a healthy lift", 3, 2, func(t *testing.T, r *rig) {
			t.Helper()
			r.startedRun()
			r.killRun()
			r.wantState("blocked")
			wantPage(t, r, acceptance.ReasonRunnerUnavailable)
			r.healthy()
			r.mustReread() // the lift commits alone
			r.mustReread() // the note settles
			r.mustReread() // the lifted receipt and the new run
			r.wantState("running")
			wantReceipt(t, r, "The runner block is lifted: a runner recorded a result again")
		}},
		{"merged without pass", 3, 1, func(t *testing.T, r *rig) {
			t.Helper()
			r.startedRun()
			r.driver.script(canaryError)
			if err := r.runLatest(); err == nil {
				t.Fatal("the runner reported no error")
			}
			r.mustReread()
			r.mergePR(150, "x", sha4, false)
			r.mustReread()
			if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
				t.Fatalf("wait reason = %q", v.WaitReason)
			}
			wantPage(t, r, acceptance.ReasonMergedWithoutPass)
			wantReceipt(t, r, "merged without a published Verify pass")
		}},
		{"ledger full", 3, 1, func(t *testing.T, r *rig) {
			t.Helper()
			r.startedRun()
			r.finishRun(failing("toggle"))
			for i := range 70 {
				r.observe(200+i, "x", fmt.Sprintf("%040x", i+1), true)
			}
			r.mustReread()
			if v := r.wantState("blocked"); v.WaitReason != "merge-ledger-full" {
				t.Fatalf("wait reason = %q", v.WaitReason)
			}
			wantPage(t, r, acceptance.ReasonLedgerFull)
			if !slices.Equal(r.labels(), []string{"lightsout:acceptance-blocked"}) {
				t.Errorf("labels = %v", r.labels())
			}
		}},
		{"suite not eligible", 3, 0, func(t *testing.T, r *rig) {
			t.Helper()
			r.mergeAll()
			r.intents.set(holdout.IntentState{Approved: "intent-2", ScenarioIDs: []string{"persist", "toggle"}})
			r.plans.edit(func(v *intake.PlanView) { v.Intent.Revision = "intent-2" })
			if _, err := r.ho.Propose(t.Context(), "qe", r.bundle(r.rev, "intent-2", nil)); err != nil {
				t.Fatal(err)
			}
			r.mustReread()
			wantReceipt(t, r, "not ready for a run")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tc.run(t, r)
			surfaces := leakSurfaces(t, r)
			wantSurfaceCounts(t, surfaces, tc.wantRows, tc.wantResults)
			wantNoSecrets(t, surfaces)
		})
	}
}

// wantSurfaceCounts asserts the scan saw the rows and run results the path leaves, so an empty surface cannot pass.
func wantSurfaceCounts(t *testing.T, surfaces map[string]string, wantRows, wantResults int) {
	t.Helper()
	rows, results := 0, 0
	for k := range surfaces {
		switch {
		case strings.HasPrefix(k, "row "):
			rows++
		case strings.HasPrefix(k, "the run result of "):
			results++
		}
	}
	if rows != wantRows || results != wantResults {
		t.Errorf("scanned %d rows and %d run results, want %d and %d", rows, results, wantRows, wantResults)
	}
}

// leakLoop drives fail, reviewed correction, rerun, and fail again past the repair cap, so the pins, the correction
// sentence and the failed, repair, blocked and page outputs all exist. It returns every revision of the suite.
func leakLoop(t *testing.T, r *rig) []holdout.Revision {
	t.Helper()
	revs := []holdout.Revision{r.rev}
	r.startedRun()
	for range 3 {
		_, rev := r.correctAndRerun(r.failAndRepair(), intentV1)
		revs = append(revs, rev)
	}
	r.finishRun(failing("toggle"))
	if v := r.wantState("blocked"); v.WaitReason != "repair-cap" {
		t.Fatalf("row = %+v", v)
	}
	return revs
}

// publicSurfaces are the surfaces a coder, an issue reader or the owner's pager can see. The rows, grants, audit chains
// and run results legitimately hold the raw revision and are left out.
func publicSurfaces(t *testing.T, r *rig) map[string]string {
	t.Helper()
	out := map[string]string{}
	for k, text := range leakSurfaces(t, r) {
		for _, prefix := range []string{"comment ", "the issue", "check runs of ", "repair request ", "repair prompt ", "page "} {
			if strings.HasPrefix(k, prefix) {
				out[k] = text
			}
		}
	}
	return out
}

// scanForAddress fails for any surface that names a revision's content address, its hex part or a 16-hex window of it.
func scanForAddress(t *testing.T, surfaces map[string]string, revs []holdout.Revision) {
	t.Helper()
	for _, rev := range revs {
		hexPart := strings.TrimPrefix(string(rev), "sha256:")
		for k, text := range surfaces {
			if strings.Contains(text, string(rev)) || strings.Contains(text, hexPart) {
				t.Errorf("%s names the suite content address %s", k, rev)
			}
			for i := 0; i+16 <= len(hexPart); i++ {
				if strings.Contains(text, hexPart[i:i+16]) {
					t.Errorf("%s holds a 16-hex window of the content address %s", k, rev)
					break
				}
			}
		}
	}
}

func TestLeak_PublicSurfacesNeverNameTheSuiteContentAddress(t *testing.T) { // SEC-11, INT-9, P3
	t.Parallel()
	const maxRefunds = 1 // not the default 3
	cfg := func(c *acceptance.Config) { c.MaxRefunds = maxRefunds }
	a := newRigSalt(t, "", nil, cfg)
	b := newRigSalt(t, "-one-private-byte-differs", nil, cfg)
	revsA, revsB := leakLoop(t, a), leakLoop(t, b)
	if len(revsA) != 4 || len(revsB) != 4 {
		t.Fatalf("%d and %d revisions, want 4", len(revsA), len(revsB))
	}
	for i := range revsA {
		if revsA[i] == revsB[i] {
			t.Fatalf("revision %d is the same in both rigs: the private bundles do not differ", i+1)
		}
	}
	surfacesA, surfacesB := publicSurfaces(t, a), publicSurfaces(t, b)
	for _, want := range []string{"comment ", "the issue", "check runs of ", "repair request ", "repair prompt ", "page "} {
		found := false
		for k := range surfacesA {
			found = found || strings.HasPrefix(k, want)
		}
		if !found {
			t.Errorf("no %q surface: the scenario writes one", want)
		}
	}
	scanForAddress(t, surfacesA, revsA)
	// The log is scanned for each rig but stays out of the equality comparison below.
	scanForAddress(t, map[string]string{"the log (rig a)": leakSurfaces(t, a)["the log"]}, revsA)
	scanForAddress(t, map[string]string{"the log (rig b)": leakSurfaces(t, b)["the log"]}, revsB)
	// The pins show the suite revision number, and the correction sentence names the failed run's number.
	var bodies []string
	for k, text := range surfacesA {
		if strings.HasPrefix(k, "comment ") {
			bodies = append(bodies, text)
		}
	}
	all := strings.Join(bodies, "\n")
	for _, n := range []string{"1", "2"} {
		mustContain(t, "the receipts", all, "- suite revision: `"+n+"`\n")
	}
	mustContain(t, "the receipts", all, "failed on suite revision `1`.")
	// The oracle negative test: two rigs whose private bundles differ in one byte publish byte-identical surfaces, so
	// nothing public is a function of the private bytes.
	if diff := cmp.Diff(surfacesA, surfacesB); diff != "" {
		t.Errorf("public surfaces depend on the private bundle (-a +b):\n%s", diff)
	}
}
