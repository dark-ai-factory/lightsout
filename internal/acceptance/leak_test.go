// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/coder"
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

	secrets := []string{canary, "tests/", "fixtures/", "entry-", "priv-", "package t //"}
	for what, text := range leakSurfaces(t, r) {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s contains %q:\n%s", what, secret, text)
			}
		}
	}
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
		row, ok := r.rowRaw(id)
		if !ok {
			t.Fatalf("row %s is missing: the scenario writes it", id)
		}
		out["row "+id] = string(row.Payload)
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
	res, err := r.ho.RunResult(t.Context(), "scheduler", r.disp.all()[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	out["the run result"] = fmt.Sprintf("%+v", res)
	return out
}
