// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/gate"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/review"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestApprovalData_DeclaredIsNonSwitchableWithoutADeclaration(t *testing.T) { // PIP-9, CON-8
	t.Parallel()
	ap := review.Approval{Generation: 2, ImpactRevision: "sha256:" + strings.Repeat("1", 64), RecoveryRevision: "sha256:" + strings.Repeat("2", 64)}
	in := &Inputs{Declared: true, Nonswitch: &nonswitch.Decision{Approval: &ap}} // no Declaration in the body
	for _, route := range []Route{RouteDark, RouteLightsOn} {
		ns, lo := approvalData(in, route, 5)
		if ns == nil || !reflect.DeepEqual(*ns, ap) || lo != nil {
			t.Errorf("route %s: nonSwitchable %+v, lightsOn %+v, want the declaration's approval and no lights-on data", route, ns, lo)
		}
	}
	// An undeclared lights-on change takes its approval data from the body, and a dark one has none.
	in = &Inputs{Declaration: &Declaration{ImpactRevision: ap.ImpactRevision, RecoveryRevision: ap.RecoveryRevision}}
	if ns, lo := approvalData(in, RouteLightsOn, 5); ns != nil || lo == nil || lo.Generation != 5 {
		t.Errorf("lights-on: %+v %+v", ns, lo)
	}
	if ns, lo := approvalData(in, RouteDark, 5); ns != nil || lo != nil {
		t.Errorf("dark: %+v %+v", ns, lo)
	}
}

func TestCheckState_UnpinnedCheckIsNeverSatisfied(t *testing.T) { // PIP-2
	t.Parallel()
	run := forge.CheckRun{Name: "ci", ProducerAppID: "666", Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess}
	unpinned := forge.RequiredCheck{Context: "ci"}
	if got := checkState([]forge.CheckRun{run}, unpinned); got == CheckSuccess {
		t.Fatal("a foreign App's success satisfied an unpinned check")
	}
	if got := checkState(nil, unpinned); got != CheckPending {
		t.Errorf("no runs: %v, want pending", got)
	}
	if got := checkState([]forge.CheckRun{run}, forge.RequiredCheck{Context: "ci", AppID: "666"}); got != CheckSuccess {
		t.Errorf("a pinned check with its App's success: %v", got)
	}
	if got := checkState([]forge.CheckRun{run}, forge.RequiredCheck{Context: "ci", AppID: "15368"}); got == CheckSuccess {
		t.Error("another App's success satisfied a pinned check")
	}
}

type fakeNonswitch struct{ out NonswitchInputs }

func (f fakeNonswitch) NonswitchInputs(context.Context, NonswitchRequest) (NonswitchInputs, error) {
	return f.out, nil
}

func TestCollectNonswitch_AuthorizationIDKeptAndMismatchRejected(t *testing.T) { // PIP-9, SEC-2
	t.Parallel()
	sha := func(c string) string { return strings.Repeat(c, 40) }
	tgt := gate.Target{Forge: "fake", Repo: "r", PR: 1, HeadSHA: sha("a"), CandidateSHA: sha("b")}
	run := func(src NonswitchInputs) nonswitch.Decision {
		t.Helper()
		v := &Verifier{d: Deps{Nonswitch: fakeNonswitch{out: src}}}
		m := &member{repo: "r", pr: forge.PullRequest{Number: 1}, issue: forge.Issue{NodeID: "node"}, baseline: sha("c")}
		c := &collected{eff: &contract.Effective{Revision: sha("d"), InstallRevision: sha("e")}}
		c.in.Gate = &gate.Decision{Target: tgt, PolicyRevision: sha("d"), InstallRevision: sha("e"), Disposition: gate.Pending}
		c.in.Oracle = &oracle.Decision{
			Target: tgt, BaselineSHA: sha("c"), PolicyRevision: sha("d"), InstallRevision: sha("e"), Kind: oracle.KindTask,
			AuthorizationID: "auth-1", Disposition: oracle.Blocked, Reasons: []oracle.Reason{oracle.ReasonOracleMissing},
		}
		c.in.Kind = string(oracle.KindTask)
		if err := v.collectNonswitch(t.Context(), m, c, tgt); err != nil {
			t.Fatal(err)
		}
		return *c.in.Nonswitch
	}
	invalid := func(d nonswitch.Decision) bool { return slices.Contains(d.Reasons, nonswitch.ReasonInvalidInput) }
	if d := run(NonswitchInputs{}); invalid(d) || d.AuthorizationID != "auth-1" {
		t.Errorf("a source that names no authorization changed the oracle's: %+v", d)
	}
	if d := run(NonswitchInputs{AuthorizationID: "auth-1"}); invalid(d) {
		t.Errorf("a source that agrees was rejected: %+v", d)
	}
	if d := run(NonswitchInputs{AuthorizationID: "other"}); !invalid(d) {
		t.Errorf("a source that names another authorization was accepted: %+v", d)
	}
}

func TestCheckState_QueuedRerunIsPending(t *testing.T) { // PIP-2
	t.Parallel()
	started := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	done := forge.CheckRun{ID: "100", Name: "ci", ProducerAppID: "15368", Status: forge.CheckCompleted, Conclusion: forge.ConclusionSuccess, Started: started}
	// A queued re-run has no start time yet and a higher ID: it is the newest run, and the check is pending again.
	queued := forge.CheckRun{ID: "101", Name: "ci", ProducerAppID: "15368", Status: forge.CheckQueued}
	rc := forge.RequiredCheck{Context: "ci", AppID: "15368"}
	for _, runs := range [][]forge.CheckRun{{done, queued}, {queued, done}} {
		if got := checkState(runs, rc); got != CheckPending {
			t.Errorf("a queued re-run over a success: %v, want pending", got)
		}
	}
	// A queued run with a lower ID than the success is older: the success stands.
	old := queued
	old.ID = "99"
	if got := checkState([]forge.CheckRun{done, old}, rc); got != CheckSuccess {
		t.Errorf("an older queued run over a success: %v, want success", got)
	}
	// The same order holds for the factory's own latest run.
	v := &Verifier{cfg: Config{FactoryAppID: "factory"}}
	fdone := done
	fdone.Name, fdone.ProducerAppID = CheckName, "factory"
	fqueued := queued
	fqueued.Name, fqueued.ProducerAppID = CheckName, "factory"
	for _, runs := range [][]forge.CheckRun{{fdone, fqueued}, {fqueued, fdone}} {
		if got := v.latestFactoryRun(runs); got == nil || got.ID != "101" {
			t.Errorf("latestFactoryRun = %+v, want the queued run 101", got)
		}
	}
}

func TestRulesMode_Enqueues(t *testing.T) { // SEC-2
	t.Parallel()
	for mode, want := range map[RulesMode]bool{RulesDark: true, RulesLightsOn: true, RulesAdvisory: false, RulesRefused: false, "bogus": false, "": false} {
		if got := mode.enqueues(); got != want {
			t.Errorf("%q.enqueues() = %v, want %v", mode, got, want)
		}
	}
}

// capturingNonswitch records the request it is asked for and lets a test change the copy it was handed.
type capturingNonswitch struct {
	got    *NonswitchRequest
	mutate func(*NonswitchRequest)
}

func (f *capturingNonswitch) NonswitchInputs(_ context.Context, req NonswitchRequest) (NonswitchInputs, error) {
	if f.mutate != nil {
		f.mutate(&req)
	}
	f.got = &req
	return NonswitchInputs{}, nil
}

func ns2decl(phase, id string) *specplan.Declared {
	return &specplan.Declared{
		Category: "schema", Rationale: "A column must exist before the code reads it.", Paths: []string{"db/migrations/**"},
		Effects: []string{"adds a nullable column"}, Callers: []string{"svc-a"}, RolloutOrder: []string{"svc-a"},
		Recovery:  specplan.Recovery{Kind: "rollback", Steps: []string{"drop the column"}},
		Migration: &specplan.Migration{ID: id, Phase: phase},
	}
}

// collectDeclared collects the non-switchable evidence of PR "b" of the plan, number 7, with the source src.
func collectDeclared(t *testing.T, prs []specplan.PR, binds []intake.Binding, src NonswitchSource) (*collected, error) {
	t.Helper()
	return collectDeclaredIn(t, nsStore(t), prs, binds, src)
}

// collectDeclaredIn is collectDeclared against the store st, which holds the merges Verify has recorded.
func collectDeclaredIn(t *testing.T, st store.Store, prs []specplan.PR, binds []intake.Binding, src NonswitchSource) (*collected, error) {
	t.Helper()
	sha := func(c string) string { return strings.Repeat(c, 40) }
	tgt := gate.Target{Forge: "fake", Repo: "r", PR: 7, HeadSHA: sha("a"), CandidateSHA: sha("b")}
	plan := &specplan.Plan{PRs: prs}
	decl := plan.Declaration("b", "node-7", 7)
	hist, err := nonswitch.History{}.Observe(decl)
	if err != nil {
		t.Fatal(err)
	}
	v := &Verifier{d: Deps{Nonswitch: src, Store: st}}
	m := &member{repo: "r", pr: forge.PullRequest{Number: 7}, issue: forge.Issue{NodeID: "node-7"}, baseline: sha("c")}
	c := &collected{
		eff:    &contract.Effective{Revision: sha("d"), InstallRevision: sha("e")},
		plan:   &intake.PlanView{Plan: plan, Bindings: binds, Histories: map[string]nonswitch.History{"b": hist}},
		planPR: "b",
	}
	c.in.Gate = &gate.Decision{Target: tgt, PolicyRevision: sha("d"), InstallRevision: sha("e"), Disposition: gate.Pending}
	c.in.Oracle = &oracle.Decision{
		Target: tgt, BaselineSHA: sha("c"), PolicyRevision: sha("d"), InstallRevision: sha("e"), Kind: oracle.KindTask,
		AuthorizationID: "auth-1", Disposition: oracle.Blocked, Reasons: []oracle.Reason{oracle.ReasonOracleMissing},
	}
	c.in.Kind = string(oracle.KindTask)
	return c, v.collectNonswitch(t.Context(), m, c, tgt)
}

func TestCollectNonswitch_RequestCarriesPlanDeclarationCopy(t *testing.T) { // PIP-9, SEC-1
	t.Parallel()
	prs := []specplan.PR{{ID: "b", NonSwitchable: ns2decl("", "")}}
	prs[0].NonSwitchable.Migration = nil
	src := &capturingNonswitch{mutate: func(r *NonswitchRequest) {
		r.Declaration.Paths[0], r.Declaration.Callers[0] = "mutated", "mutated"
		r.Declaration.Rationale = "mutated"
	}}
	c, err := collectDeclared(t, prs, nil, src)
	if err != nil {
		t.Fatal(err)
	}
	if src.got.Change != "node-7" || src.got.Declaration == nil {
		t.Fatalf("request = %+v", src.got)
	}
	want := (&specplan.Plan{PRs: prs}).Declaration("b", "node-7", 7)
	want.Paths[0], want.Callers[0], want.Rationale = "mutated", "mutated", "mutated"
	if !reflect.DeepEqual(src.got.Declaration, want) {
		t.Errorf("the request's declaration is not the plan's: %+v", src.got.Declaration)
	}
	if got := c.in.Nonswitch.Record; got != nil && got.Declaration.Rationale == "mutated" {
		t.Error("the evaluation saw the source's mutation")
	}
	// A mutation that reaches the evaluated declaration makes it differ from the history's: invalid input.
	if d := c.in.Nonswitch; d.Disposition == nonswitch.Error || slices.Contains(d.Reasons, nonswitch.ReasonInvalidInput) {
		t.Errorf("the evaluation saw the source's mutation: %s %v", d.Disposition, d.Reasons)
	}
	if c.plan.Plan.PRs[0].NonSwitchable.Paths[0] == "mutated" {
		t.Error("the plan was mutated through the request")
	}
	// A switchable change gets no declaration.
	src = &capturingNonswitch{}
	if _, err = collectDeclared(t, []specplan.PR{{ID: "b"}}, nil, src); err != nil {
		t.Fatal(err)
	}
	if src.got.Declaration != nil || src.got.ExpandPR != 0 || src.got.ExpandChange != "" {
		t.Errorf("a switchable change's request = %+v", src.got)
	}
}

// migrationOf is the migration obligation of a decision.
func migrationOf(t *testing.T, d *nonswitch.Decision) nonswitch.Obligation {
	t.Helper()
	for _, o := range d.Obligations {
		if o.ID == nonswitch.IDMigration {
			return o
		}
	}
	t.Fatalf("no migration obligation in %+v", d.Obligations)
	return nonswitch.Obligation{}
}

func TestCollectNonswitch_ExpandKeyFromPlanBindings(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	expand := func(id string) specplan.PR { return specplan.PR{ID: id, NonSwitchable: ns2decl("expand", "m1")} }
	contractPR := specplan.PR{ID: "b", NonSwitchable: ns2decl("contract", "m1")}
	bind := func(pr string, n int, change string) intake.Binding {
		return intake.Binding{PR: pr, Number: n, Change: change}
	}
	tests := []struct {
		name       string
		prs        []specplan.PR
		binds      []intake.Binding
		wantPR     int
		wantChange string
		wantDisp   nonswitch.Disposition
		wantReason nonswitch.Reason
	}{
		{
			"bound",
			[]specplan.PR{expand("a"), contractPR},
			[]intake.Binding{bind("a", 5, "node-5"), bind("b", 7, "node-7")},
			5, "node-5", nonswitch.Pending, nonswitch.ReasonAwaitingExpandTrain,
		},
		{
			"duplicate expand",
			[]specplan.PR{expand("a"), expand("c"), contractPR},
			[]intake.Binding{bind("a", 5, "node-5"), bind("c", 6, "node-6")},
			0, "", nonswitch.Blocked, nonswitch.ReasonExpandNotInPlan,
		},
		{"missing expand", []specplan.PR{contractPR}, nil, 0, "", nonswitch.Blocked, nonswitch.ReasonExpandNotInPlan},
		{
			"unbound expand",
			[]specplan.PR{expand("a"), contractPR},
			[]intake.Binding{bind("b", 7, "node-7")},
			0, "", nonswitch.Pending, nonswitch.ReasonExpandNotBound,
		},
		{
			"binding without a number",
			[]specplan.PR{expand("a"), contractPR},
			[]intake.Binding{bind("a", 0, "node-5")},
			0, "", nonswitch.Pending, nonswitch.ReasonExpandNotBound,
		},
		{
			"binding without a change",
			[]specplan.PR{expand("a"), contractPR},
			[]intake.Binding{bind("a", 5, "")},
			0, "", nonswitch.Pending, nonswitch.ReasonExpandNotBound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			src := &capturingNonswitch{}
			c, err := collectDeclared(t, tt.prs, tt.binds, src)
			if err != nil {
				t.Fatal(err)
			}
			if src.got.ExpandPR != tt.wantPR || src.got.ExpandChange != tt.wantChange {
				t.Errorf("expand key = %d %q, want %d %q", src.got.ExpandPR, src.got.ExpandChange, tt.wantPR, tt.wantChange)
			}
			d := c.in.Nonswitch
			o := migrationOf(t, d)
			if o.Disposition != tt.wantDisp || o.Reason != tt.wantReason {
				t.Errorf("migration = %s %s, want %s %s", o.Disposition, o.Reason, tt.wantDisp, tt.wantReason)
			}
			if tt.wantReason != nonswitch.ReasonExpandNotInPlan {
				for _, ob := range d.Obligations {
					if ob.Reason == nonswitch.ReasonExpandNotInPlan {
						t.Errorf("obligation %+v: expand-not-in-plan where the plan names its expand", ob)
					}
				}
			}
			if tt.wantDisp == nonswitch.Blocked && d.Disposition != nonswitch.Blocked {
				t.Errorf("decision = %s, want blocked", d.Disposition)
			}
		})
	}
}

func TestCollectNonswitch_PlannedButUnboundExpandIsNotAHeadBlock(t *testing.T) { // PIP-9, PIP-1
	t.Parallel()
	prs := []specplan.PR{
		{ID: "a", NonSwitchable: ns2decl("expand", "m1")}, {ID: "b", NonSwitchable: ns2decl("contract", "m1")},
	}
	verdictOf := func(d *nonswitch.Decision) *Verdict {
		disp, reason := mapNonswitch(d.Disposition)
		return &Verdict{Disposition: disp, Stages: []Stage{{ID: StageNonswitch, Disposition: disp, Reasons: []string{reason}}}}
	}
	headBlocked := func(v *Verdict) bool {
		st := prState{Candidates: []candidateState{{SHA: "c1", Head: "h1", State: stateEvaluated}}}
		if v.Disposition == Blocked {
			st.Candidates[0].State = stateBlocked
			st.Candidates[0].noteBlock(v)
		}
		return st.blockedHead("h1", "") != nil
	}
	unbound, err := collectDeclared(t, prs, []intake.Binding{{PR: "b", Number: 7, Change: "node-7"}}, &capturingNonswitch{})
	if err != nil {
		t.Fatal(err)
	}
	if v := verdictOf(unbound.in.Nonswitch); v.Disposition == Blocked || headBlocked(v) {
		t.Errorf("a planned but unbound expand: verdict %s, head blocked %v, want neither", v.Disposition, headBlocked(v))
	}
	// A plan with no expand at all is a block that sticks to the head, for contrast.
	missing, err := collectDeclared(t, prs[1:], nil, &capturingNonswitch{})
	if err != nil {
		t.Fatal(err)
	}
	if v := verdictOf(missing.in.Nonswitch); v.Disposition != Blocked || !headBlocked(v) {
		t.Errorf("no expand in the plan: verdict %s, want a blocked head", v.Disposition)
	}
	// Once the binding appears the same head is evaluated again, with no push, and the contract waits for the train.
	bound, err := collectDeclared(t, prs, []intake.Binding{{PR: "a", Number: 5, Change: "node-5"}, {PR: "b", Number: 7, Change: "node-7"}}, &capturingNonswitch{})
	if err != nil {
		t.Fatal(err)
	}
	if o := migrationOf(t, bound.in.Nonswitch); o.Reason != nonswitch.ReasonAwaitingExpandTrain {
		t.Errorf("after the binding: migration = %+v, want awaiting-expand-train", o)
	}
}

// sourceOf is a NonswitchSource that returns fixed inputs.
type sourceOf NonswitchInputs

func (s sourceOf) NonswitchInputs(context.Context, NonswitchRequest) (NonswitchInputs, error) {
	return NonswitchInputs(s), nil
}

// qualifiedExpand is a well-formed, qualified expand evidence of pull request pr of repo "r", merged as the full SHA
// mergeSHA, for the migration "m1".
func qualifiedExpand(t *testing.T, pr int, change, mergeSHA string) *nonswitch.ExpandEvidence {
	t.Helper()
	rec := sealedExpandRecord(t, pr, change, mergeSHA)
	rec.Repo = "r"
	rec.ApprovalRevision = review.ApprovalManifest{
		Forge: rec.Forge, Repo: string(rec.Repo), PR: rec.PR, Generation: rec.Generation, HeadSHA: rec.HeadSHA,
		ImpactRevision: rec.ImpactRevision, RecoveryRevision: rec.RecoveryRevision, Callers: rec.Declaration.Callers,
		RolloutOrder: rec.Declaration.RolloutOrder,
	}.Digest()
	return &nonswitch.ExpandEvidence{
		Record: rec, MergeSHA: mergeSHA, Train: "train-1", Qualification: "sha256:" + strings.Repeat("9", 64), Qualified: true, Seq: 1,
	}
}

// storedExpand is what Verify holds of the expand pull request 5: a merge row and the stored record row. The zero
// value is not stored; defaultExpand is the whole, matching state.
type storedExpand struct {
	merged, hadPass bool
	node, commit    string
	noDigest        bool
	rec             *nonswitch.Record // the stored record: nil stores no row
	damagedRow      bool
}

func defaultExpand(t *testing.T, merge string) storedExpand {
	t.Helper()
	rec := qualifiedExpand(t, 5, "node-5", merge).Record
	return storedExpand{merged: true, hadPass: true, node: "node-5", commit: merge, rec: &rec}
}

// putExpandMerge writes the merged pull request 5 of repo "r" the way Verify records it, and its record row.
func putExpandMerge(t *testing.T, st store.Store, e storedExpand) {
	t.Helper()
	if !e.merged {
		return
	}
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		prs, row, err := getPR(ctx, tx, "r", 5)
		if err != nil {
			return err
		}
		prs.PR, prs.Node, prs.Head = 5, e.node, nsSHA("a")
		prs.Merged = &mergedState{Head: nsSHA("a"), Commit: e.commit, At: time.Now().UTC().Format(time.RFC3339Nano), By: "fake:u", HadPass: e.hadPass}
		if e.rec != nil && !e.noDigest {
			prs.Merged.NonswitchRecord = e.rec.Digest()
		}
		if perr := putPR(ctx, tx, "r", &prs, row); perr != nil {
			return perr
		}
		if e.rec == nil {
			return nil
		}
		payload, err := encodeNonswitchRow(5, e.commit, e.rec)
		if err != nil {
			return err
		}
		if e.damagedRow {
			payload = []byte(`{"v":1,"junk":true}`)
		}
		return putNonswitchRecord(ctx, tx, "r", 5, e.commit, payload)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCollectNonswitch_SourceEvidenceNeverPassesForAnotherExpand(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	expand := func(id string) specplan.PR { return specplan.PR{ID: id, NonSwitchable: ns2decl("expand", "m1")} }
	contractPR := specplan.PR{ID: "b", NonSwitchable: ns2decl("contract", "m1")}
	prs := []specplan.PR{expand("a"), contractPR}
	bound := []intake.Binding{{PR: "a", Number: 5, Change: "node-5"}, {PR: "b", Number: 7, Change: "node-7"}}
	merge := strings.Repeat("e", 40)
	// The fixture is bound when the record is the plan's expand and Verify holds that merge and record: the decision
	// is not an error.
	st := nsStore(t)
	putExpandMerge(t, st, defaultExpand(t, merge))
	c, err := collectDeclaredIn(t, st, prs, bound, sourceOf{Expand: qualifiedExpand(t, 5, "node-5", merge)})
	if err != nil {
		t.Fatal(err)
	}
	if c.in.Nonswitch.Disposition == nonswitch.Error {
		t.Fatalf("the fixture's evidence is not bound: %+v", c.in.Nonswitch.Obligations)
	}
	tests := []struct {
		name  string
		binds []intake.Binding
		prs   []specplan.PR
		src   sourceOf
	}{
		{"a record of another expand PR", bound, prs, sourceOf{Expand: qualifiedExpand(t, 6, "node-6", merge)}},
		{"an assignment of another change", bound, prs, sourceOf{
			Expand:   qualifiedExpand(t, 5, "node-5", merge),
			Contract: &nonswitch.ContractAssignment{Change: "node-8", Train: "train-2", Seq: 2, ExpandMerge: merge, ExpandTrain: "train-1"},
		}},
		{"expand evidence with no bound expand", nil, []specplan.PR{contractPR}, sourceOf{Expand: qualifiedExpand(t, 5, "node-5", merge)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := nsStore(t)
			putExpandMerge(t, st, defaultExpand(t, merge))
			c, err := collectDeclaredIn(t, st, tt.prs, tt.binds, tt.src)
			if err != nil {
				t.Fatal(err)
			}
			d := c.in.Nonswitch
			if d.Disposition == nonswitch.Pass {
				t.Fatalf("decision = pass, want never a pass: %+v", d.Obligations)
			}
			for _, o := range d.Obligations {
				if o.ID == nonswitch.IDMigration && o.Disposition == nonswitch.Pass {
					t.Errorf("migration passed: %+v", o)
				}
			}
			if d.Record != nil {
				t.Error("a decision for evidence of another expand holds a record")
			}
			if d.Disposition != nonswitch.Error {
				t.Errorf("decision = %s %v, want an error", d.Disposition, d.Reasons)
			}
			if tt.name != "a record of another expand PR" && !slices.Contains(d.Reasons, nonswitch.ReasonInvalidInput) {
				t.Errorf("reasons = %v, want invalid input", d.Reasons)
			}
		})
	}
}

func TestCollectNonswitch_SourceExpandMustBeVerifysStoredRecord(t *testing.T) { // PIP-9, SEC-1, SEC-11
	t.Parallel()
	prs := []specplan.PR{
		{ID: "a", NonSwitchable: ns2decl("expand", "m1")}, {ID: "b", NonSwitchable: ns2decl("contract", "m1")},
	}
	bound := []intake.Binding{{PR: "a", Number: 5, Change: "node-5"}, {PR: "b", Number: 7, Change: "node-7"}}
	merge := strings.Repeat("e", 40)
	src := func() sourceOf {
		return sourceOf{
			Expand:   qualifiedExpand(t, 5, "node-5", merge),
			Contract: &nonswitch.ContractAssignment{Change: "node-7", Train: "train-2", Seq: 2, ExpandMerge: merge, ExpandTrain: "train-1"},
		}
	}
	other := qualifiedExpand(t, 5, "node-5", merge).Record
	other.Declaration.Rationale = "another rationale, sealed again"
	other.DeclarationDigest = other.Declaration.Digest()
	tests := []struct {
		name string
		mod  func(e *storedExpand)
	}{
		{"no merge row", func(e *storedExpand) { e.merged = false }},
		{"merge without the factory's pass", func(e *storedExpand) { e.hadPass = false }},
		{"merge of another commit", func(e *storedExpand) { e.commit = strings.Repeat("f", 40) }},
		{"merged node is not the planned change", func(e *storedExpand) { e.node = "node-9" }},
		{"merge with no record digest", func(e *storedExpand) { e.noDigest = true }},
		{"stored record with another digest", func(e *storedExpand) { e.rec = &other }},
		{"record row damaged", func(e *storedExpand) { e.damagedRow = true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := defaultExpand(t, merge)
			tt.mod(&e)
			st := nsStore(t)
			putExpandMerge(t, st, e)
			c, err := collectDeclaredIn(t, st, prs, bound, src())
			if err != nil {
				t.Fatal(err)
			}
			d := c.in.Nonswitch
			for _, o := range d.Obligations {
				if o.ID == nonswitch.IDMigration && o.Disposition == nonswitch.Pass {
					t.Errorf("migration passed: %+v", o)
				}
			}
			if d.Disposition != nonswitch.Error || !slices.Contains(d.Reasons, nonswitch.ReasonInvalidInput) {
				t.Errorf("decision = %s %v, want an error with invalid input", d.Disposition, d.Reasons)
			}
		})
	}
	t.Run("everything stored", func(t *testing.T) {
		t.Parallel()
		st := nsStore(t)
		putExpandMerge(t, st, defaultExpand(t, merge))
		c, err := collectDeclaredIn(t, st, prs, bound, src())
		if err != nil {
			t.Fatal(err)
		}
		d := c.in.Nonswitch
		if o := migrationOf(t, d); o.Disposition != nonswitch.Pass {
			t.Errorf("migration = %+v, want a pass; decision %s %v", o, d.Disposition, d.Reasons)
		}
	})
}
