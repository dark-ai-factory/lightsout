// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// eachStore runs the test on the in-memory store and, when LIGHTSOUT_TEST_POSTGRES_URL is set, on PostgreSQL.
func eachStore(t *testing.T, fn func(t *testing.T, mk storeMaker)) {
	t.Helper()
	for _, kind := range []string{"mem", "pg"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			mk := memStore
			if kind == "pg" {
				base := needPG(t)
				mk = func(t *testing.T, clock func() time.Time) store.Store {
					t.Helper()
					return openPG(t, base, clock)
				}
			}
			fn(t, mk)
		})
	}
}

func fixRig(t *testing.T, mk storeMaker) *rig {
	t.Helper()
	return newRig(t, func(o *rigOpts) { o.mk = mk })
}

// svcWith is the svc contract of the rig with the lines added to its fixes.
func svcWith(fixes string) contractAt {
	return contractAt{dir: "svc", yaml: "paths:\n  writable: ['src/**', 'docs/**', 'api/**', 'locked/**']\n  readOnly: ['api/**']\n  forbidden: ['locked/**']\n" +
		fixOracleYAML + fixes}
}

const (
	svcRequireSwitch = "fixes:\n  requireSwitch: true\n"
	svcNoClasses     = "fixes:\n  unflagged: []\n"
)

// svcSwitchChild requires a switch below the topmost contract that opens a class: the owner of src/ closes it again.
var svcSwitchChild = contractAt{dir: "svc/src", yaml: svcRequireSwitch}

// svcChildNoClasses is a contract below the topmost one that closes every class again.
var svcChildNoClasses = contractAt{dir: "svc/src", yaml: svcNoClasses}

// svcRoundingChild narrows the class of svcContract to the response total.
var svcRoundingChild = contractAt{dir: "svc/src", yaml: "fixes:\n  unflagged:\n    - name: total-only\n      boundaries: [http-api]\n      operations: [update]\n      fields: [total]\n"}

// svcSilent is the svc contract with no fixes field at all: the owner opens nothing.
var svcSilent = contractAt{dir: "svc", yaml: "paths:\n  writable: ['src/**', 'docs/**']\n"}

func factoryBodies(r *rig, i forge.Issue) []string {
	var out []string
	cs := r.factoryComments(i)
	for k := range cs {
		out = append(out, cs[k].Body)
	}
	return out
}

func anyContains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func (r *rig) featureFix(i forge.Issue) string {
	r.t.Helper()
	row, _, ok := r.featureRow(i.NodeID)
	if !ok {
		return ""
	}
	var w struct {
		FixRevision string `json:"fix_revision"`
	}
	if err := json.Unmarshal(row.Payload, &w); err != nil {
		r.t.Fatal(err)
	}
	return w.FixRevision
}

// wantMatchingAuthorization checks that the matching authorization is recorded and shown: the contract revision and
// the class that admitted the record at each level of the root-plus-child stack (INT-17). It returns the revision.
func wantMatchingAuthorization(t *testing.T, r *rig, i forge.Issue, fr *fixRow) string {
	t.Helper()
	wantRev := strings.Repeat("a", 39) + "1"
	wantMatches := []fix.ClassMatch{{Source: "svc/.factory.yaml", Class: "rounding"}, {Source: "svc/src/.factory.yaml", Class: "total-only"}}
	if fr.Fix.Recorded.ContractRevision != wantRev || !cmp.Equal(fr.Fix.Recorded.Matches, wantMatches) {
		t.Errorf("recorded authorization = %q %v, want %q %v", fr.Fix.Recorded.ContractRevision, fr.Fix.Recorded.Matches, wantRev, wantMatches)
	}
	for _, want := range []string{
		"Authorized by class `rounding` in `svc/.factory.yaml` at contract revision `" + wantRev + "`",
		"Authorized by class `total-only` in `svc/src/.factory.yaml` at contract revision `" + wantRev + "`",
	} {
		if !anyContains(factoryBodies(r, i), want) {
			t.Errorf("no receipt says %q:\n%q", want, factoryBodies(r, i))
		}
	}
	return wantRev
}

func TestFix_ClassifiedFixAsksQE(t *testing.T) { // INT-17
	t.Parallel()
	eachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := fixRig(t, mk)
		i := r.fixRecordingIssue()
		if !has(r.labels(i), "lightsout:intake-fix-recording") {
			t.Errorf("labels = %v", r.labels(i))
		}
		req, ok := r.sw.last(i.NodeID)
		if !ok || req.Kind != intake.ScenarioKindFix || !strings.HasPrefix(req.Key, "intake-fix/") || req.Round != 1 ||
			!cmp.Equal(req.Paths, []string{"svc/src/a.go"}) {
			t.Fatalf("request = %+v", req)
		}
		if n := r.sw.callsOfKind(intake.ScenarioKindFeature); n != 0 {
			t.Errorf("%d feature scenario requests", n)
		}
		if _, _, found := r.featureRow(i.NodeID); found || r.pw.calls() != 0 {
			t.Errorf("a plan was started before the fix was recorded: feature row %v, %d plan requests", found, r.pw.calls())
		}
		if f := r.fixOf(i); f.Fix == nil || f.Fix.Requested != req.Key || f.Fix.Recorded != nil {
			t.Errorf("fix = %+v", f.Fix)
		}
		r.settleAll(i) // asking again changes nothing
		if r.sw.calls() != 1 {
			t.Errorf("%d requests after settling", r.sw.calls())
		}
		ts := r.transitions(i.NodeID)
		if last := ts[len(ts)-1]; last.Target != "fix-recording" || last.Attrs["basis"] != "fix-requested" {
			t.Errorf("last transition %s %v", last.Target, last.Attrs)
		}
		// A feature's scenario key is another namespace: the same issue asked for scenarios gets another key.
		f := r.typedIssue(intake.TypeFeature)
		freq, _ := r.sw.last(f.NodeID)
		if freq.Kind != intake.ScenarioKindFeature || strings.HasPrefix(freq.Key, "intake-fix/") {
			t.Errorf("feature request = %+v", freq)
		}
	})
}

func TestFix_AuthorizedRecordGoesToPlanning(t *testing.T) { // INT-17, INT-10
	t.Parallel()
	eachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := fixRig(t, mk)
		r.pol.set(t, 1, svcContract, svcRoundingChild)
		i := r.fixRecordingIssue()
		grants := r.grants()
		d := r.fixDraft(i)
		rev := r.submitFix(i, d)
		if rev == "" {
			t.Fatal("no revision")
		}
		row, st := r.mustRow(i)
		if st.State != "planning" || row.ApprovedRevision == "" || row.CurrentRevision != "" {
			t.Fatalf("state %s, approved %q, current %q", st.State, row.ApprovedRevision, row.CurrentRevision)
		}
		if r.grants() != grants {
			t.Error("a decision was granted: nobody approves a fix record")
		}
		fr := r.fixOf(i)
		if fr.Fix == nil || fr.Fix.Recorded == nil || fr.Fix.Recorded.Revision != rev || fr.Fix.Recorded.PolicyGeneration != 1 ||
			fr.Fix.AnsweredKey != d.Key || fr.FixReturn != nil {
			t.Fatalf("fix = %+v", fr)
		}
		wantRev := wantMatchingAuthorization(t, r, i, &fr)
		f := r.feat(i)
		if f.State != "planning" || f.Kind != intake.TypeFix || f.Key != specplan.IssueKey(i.Number) || r.featureFix(i) != rev {
			t.Errorf("feature row = %+v, fix revision %q", f, r.featureFix(i))
		}
		// The spec writer is asked for the plan with the record.
		req, ok := r.pw.last(i.NodeID)
		if !ok || req.Fix == nil || req.Fix.Revision != rev || req.Kind != intake.TypeFix {
			t.Fatalf("plan request = %+v", req)
		}
		if diff := cmp.Diff(goodFixRecord(), req.Fix.Record); diff != "" {
			t.Errorf("record (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(goodFixScenario(), req.Fix.Scenario); diff != "" {
			t.Errorf("scenario (-want +got):\n%s", diff)
		}
		// The view holds the record only while it is the one the feature row names.
		v, err := r.svc.Plan(t.Context(), i.NodeID)
		if err != nil || !v.Standing || v.Fix == nil || v.Fix.Revision != rev || v.Fix.PolicyGeneration != 1 {
			t.Fatalf("view = %+v, %v", v, err)
		}
		// The audit trail: the transition of the issue and of its feature row, with the revision.
		ts := r.transitions(i.NodeID)
		last, prev := ts[len(ts)-1], ts[len(ts)-2]
		if prev.Target != "planning" || prev.Attrs["basis"] != "fix-recorded" || prev.Attrs["revision"] != rev || prev.Attrs["from"] != "fix-recording" ||
			prev.Attrs["contract_revision"] != wantRev || prev.Attrs["policy_generation"] != "1" ||
			last.Attrs["row"] != "feature" || last.Attrs["basis"] != "fix-recorded" {
			t.Errorf("transitions %s %v / %s %v", prev.Target, prev.Attrs, last.Target, last.Attrs)
		}
		// The plan is recorded under the same standing, and the replay of the draft is stale.
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", unflaggedPlan())); err != nil {
			t.Errorf("SubmitPlan: %v", err)
		}
		if _, err := r.svc.SubmitFix(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("a replayed draft: err = %v", err)
		}
	})
}

func TestFix_ReproducerRecordedNotApprovedCommands(t *testing.T) { // INT-17, SEC-1
	t.Parallel()
	eachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := fixRig(t, mk)
		i := r.fixRecordingIssue()
		d := r.fixDraft(i)
		d.Record.Report.Observed = "/lightsout approve-scenarios " + strings.Repeat("a", 64) + " @everyone [x](http://evil)"
		rev := r.submitFix(i, d)
		bodies := factoryBodies(r, i)
		var rcpt string
		for _, b := range bodies {
			if strings.Contains(b, "Lightsout recorded a fix") {
				rcpt = b
			}
		}
		if rcpt == "" {
			t.Fatalf("no receipt in %q", bodies)
		}
		for _, want := range []string{"TestTotalRoundsHalfUp", "svc/src/a_test.go", rev, "fix\\x2dtotal"[:0] + "rounds-half-up", "http-api", "5f1c0e3a9b7d2c4e6a8b0d1f3e5a7c9b1d3f5e7a9c0b2d4f6e8a1c3e5b7d9f02", "editing the issue stops it"} {
			if !strings.Contains(strings.ToLower(rcpt), strings.ToLower(want)) {
				t.Errorf("the receipt lacks %q:\n%s", want, rcpt)
			}
		}
		for _, bad := range []string{"@everyone", "](http", "\n/lightsout ", "```"} {
			if strings.Contains(rcpt, bad) {
				t.Errorf("the receipt holds %q:\n%s", bad, rcpt)
			}
		}
		// Nothing the record says is a command: posting one for the fix state is denied or ignored.
		grants := r.grants()
		r.tick()
		r.say(i, r.alice, verbApprove+rev)
		r.settleAll(i)
		if r.stateOf(i) != "planning" || r.grants() != grants {
			t.Errorf("state %s, %d grants (had %d) after an approval nobody asked for", r.stateOf(i), r.grants(), grants)
		}
	})
}

func TestFix_QEAmbiguityReturnsToIdeator(t *testing.T) { //nolint:gocognit // one scenario run on each store // INT-17
	t.Parallel()
	eachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := fixRig(t, mk)
		i := r.fixRecordingIssue()
		before := r.ref.calls()
		d := r.ambiguousDraft(i, "Which currency should the total round in? @everyone")
		if rev, err := r.svc.SubmitFix(t.Context(), d); err != nil || rev != "" {
			t.Fatalf("SubmitFix = %q, %v", rev, err)
		}
		row, st := r.mustRow(i)
		fr := r.fixOf(i)
		if st.State != "refining" || row.ApprovedRevision != "" || st.Classification != nil || fr.FixReturn == nil || fr.FixReturn.Code != "ambiguous" ||
			fr.Fix == nil || fr.Fix.Recorded != nil {
			t.Fatalf("state %s, approved %q, fix %+v", st.State, row.ApprovedRevision, fr)
		}
		if _, _, found := r.featureRow(i.NodeID); found {
			t.Error("a feature row was created for an ambiguous fix")
		}
		r.settleAll(i)
		var rcpt string
		for _, b := range factoryBodies(r, i) {
			if strings.Contains(b, "needs this fix clarified") {
				rcpt = b
			}
		}
		if !strings.Contains(rcpt, "Which currency") || strings.Contains(rcpt, "@everyone") || !strings.Contains(rcpt, "Clarify in a reply") {
			t.Errorf("receipt:\n%s", rcpt)
		}
		// The refiner is asked again, and told why.
		if r.ref.calls() != before+1 {
			t.Fatalf("%d refinement requests, want one more", r.ref.calls()-before)
		}
		r.ref.mu.Lock()
		req := r.ref.reqs[len(r.ref.reqs)-1]
		r.ref.mu.Unlock()
		if req.FixReturn == nil || req.FixReturn.Code != "ambiguous" || !strings.Contains(req.FixReturn.Text, "Which currency") {
			t.Errorf("request note = %+v", req.FixReturn)
		}
		// The ideator's reply is new input: a new refinement key.
		key := r.key(i)
		r.tick()
		r.say(i, r.alice, "Use euros.")
		r.settleAll(i)
		if r.key(i) == key || r.ref.calls() != before+2 {
			t.Errorf("key %q after the reply (was %q), %d requests", r.key(i), key, r.ref.calls()-before)
		}
		if _, err := r.svc.SubmitFix(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("an answered request: err = %v", err)
		}
		ts := r.transitions(i.NodeID)
		found := false
		for _, e := range ts {
			found = found || (e.Target == "refining" && e.Attrs["basis"] == "fix-ambiguous")
		}
		if !found {
			t.Error("no fix-ambiguous transition")
		}
	})
}

func TestFix_PrecheckRefusalReturnsToRefining(t *testing.T) { //nolint:gocognit // one table run on each store // INT-17, INT-10
	t.Parallel()
	tests := []struct {
		name string
		mod  func(r *rig, d *intake.FixDraft)
		code string
		text string
	}{
		{"outside the class", func(_ *rig, d *intake.FixDraft) { d.Record.Deltas[0].Field = "discount" }, "outside-class", "outside the classes"},
		{"reproducer not writable", func(_ *rig, d *intake.FixDraft) { d.Record.Reproducer.Path = "svc/api/x_test.go" }, "reproducer-path", "reproducer test"},
		{"another oracle", func(_ *rig, d *intake.FixDraft) { d.Record.Oracle.WorkflowRevision = strings.Repeat("b", 40) }, "oracle-mismatch", "oracle in the record"},
		{"requires a switch", func(r *rig, _ *intake.FixDraft) { r.pol.set(r.t, 2, svcContract, svcSwitchChild) }, "switch-required", "area requires a switch: propose it as a Feature"},
		{"no class", func(r *rig, _ *intake.FixDraft) { r.pol.set(r.t, 2, svcWith(svcNoClasses)) }, "no-fix-class", "propose it as a Feature"},
		{"silent owner", func(r *rig, _ *intake.FixDraft) { r.pol.set(r.t, 2, svcSilent) }, "no-fix-class", "propose it as a Feature"},
		{"no policy", func(r *rig, _ *intake.FixDraft) { r.pol.setErr(activation.ErrNoActivePolicy) }, "no-fix-class", "propose it as a Feature"},
		{"a blocked policy", func(r *rig, _ *intake.FixDraft) { r.pol.setErr(&activation.BlockedError{}) }, "no-fix-class", "propose it as a Feature"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			eachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r := fixRig(t, mk)
				i := r.fixRecordingIssue()
				d := r.fixDraft(i)
				tt.mod(r, &d)
				rev, err := r.svc.SubmitFix(t.Context(), d)
				if err != nil || rev != "" {
					t.Fatalf("SubmitFix = %q, %v", rev, err)
				}
				r.settleAll(i)
				row, st := r.mustRow(i)
				fr := r.fixOf(i)
				if st.State != "refining" || row.ApprovedRevision != "" || fr.FixReturn == nil || fr.FixReturn.Code != tt.code {
					t.Fatalf("state %s, approved %q, fix return %+v, want %s", st.State, row.ApprovedRevision, fr.FixReturn, tt.code)
				}
				if _, _, found := r.featureRow(i.NodeID); found || r.pw.calls() != 0 || r.featureFix(i) != "" {
					t.Error("a feature row or a plan request exists for a refused fix")
				}
				if !anyContains(factoryBodies(r, i), tt.text) {
					t.Errorf("no receipt says %q:\n%q", tt.text, factoryBodies(r, i))
				}
				r.ref.mu.Lock()
				req := r.ref.reqs[len(r.ref.reqs)-1]
				r.ref.mu.Unlock()
				if req.FixReturn == nil || req.FixReturn.Code != tt.code {
					t.Errorf("the refiner was told %+v", req.FixReturn)
				}
				if _, err := r.svc.SubmitFix(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
					t.Errorf("a retry of the refused draft: err = %v", err)
				}
				ts := r.transitions(i.NodeID)
				if last := ts[len(ts)-1]; last.Target != "refining" || last.Attrs["basis"] != "fix-unauthorized" {
					t.Errorf("last transition %s %v", last.Target, last.Attrs)
				}
			})
		})
	}
}

func TestFix_ProposalUnderRequireSwitchRefused(t *testing.T) { // INT-10, INT-17
	t.Parallel()
	for _, tt := range []struct {
		name string
		pol  []contractAt
		code string
	}{
		{"requireSwitch", []contractAt{svcWith(svcRequireSwitch)}, "fix-needs-switch"},
		{"silent owner", []contractAt{svcSilent}, "no-fix-class"},
		{"an owner with an empty class list", []contractAt{svcWith(svcNoClasses)}, "no-fix-class"},                       // INT-17, SEC-11
		{"a child with an empty class list under classes", []contractAt{svcContract, svcChildNoClasses}, "no-fix-class"}, // INT-17, SEC-11
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			eachStore(t, func(t *testing.T, mk storeMaker) {
				t.Helper()
				r := fixRig(t, mk)
				r.pol.set(t, 1, tt.pol...)
				i := r.opened(r.alice, "Round the total", "please")
				d := ideaDraft(r, i, "svc/src/a.go")
				d.Type = intake.TypeFix
				if _, err := r.svc.Submit(t.Context(), d); err != nil {
					t.Fatal(err)
				}
				r.deliver(i)
				_, st := r.mustRow(i)
				if st.State != "refused" || st.Refusal == nil || len(st.Refusal.Reasons) != 1 || st.Refusal.Reasons[0].Code != tt.code {
					t.Fatalf("state %s, refusal %+v", st.State, st.Refusal)
				}
				if !anyContains(factoryBodies(r, i), "propose it as a Feature") {
					t.Errorf("the refusal does not say what to do:\n%q", factoryBodies(r, i))
				}
				// The same paths as a feature are fine: that is the next step.
				i2 := r.opened(r.alice, "Round the total as a feature", "please")
				if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i2, "svc/src/a.go")); err != nil {
					t.Fatal(err)
				}
				r.deliver(i2)
				if got := r.stateOf(i2); got != "proposed" {
					t.Errorf("the feature is %s, want proposed", got)
				}
			})
		})
	}
	t.Run("the policy moves under an open proposal", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Round the total", "please")
		d := ideaDraft(r, i, "svc/src/a.go")
		d.Type = intake.TypeFix
		if _, err := r.svc.Submit(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		if got := r.stateOf(i); got != "proposed" {
			t.Fatalf("state %s, want proposed", got)
		}
		r.pol.set(t, 2, svcWith(svcRequireSwitch))
		r.deliver(i)
		_, st := r.mustRow(i)
		if st.State != "refused" || st.Refusal == nil || st.Refusal.Reasons[0].Code != "fix-needs-switch" {
			t.Errorf("state %s, refusal %+v", st.State, st.Refusal)
		}
	})
}

func TestFix_Denials(t *testing.T) { //nolint:gocognit // one table of denials // INT-17, INT-10, SEC-1, NFR-5
	t.Parallel()
	t.Run("a draft that does not answer the request", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.fixRecordingIssue()
		good := r.fixDraft(i)
		bad := map[string]func(d *intake.FixDraft){
			"another key":     func(d *intake.FixDraft) { d.Key = "intake-fix/" + strings.Repeat("0", 64) },
			"a truncated key": func(d *intake.FixDraft) { d.Key = d.Key[:len(d.Key)-1] },
			"another node":    func(d *intake.FixDraft) { d.NodeID = "I_nope" },
			"another repo":    func(d *intake.FixDraft) { d.Repo = r.repo2 },
			"another number":  func(d *intake.FixDraft) { d.Number += 5 },
		}
		for name, mod := range bad {
			d := good
			mod(&d)
			if _, err := r.svc.SubmitFix(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
				t.Errorf("%s: err = %v, want ErrStaleDraft", name, err)
			}
		}
		if r.stateOf(i) != "fix-recording" {
			t.Errorf("state %s after denied drafts", r.stateOf(i))
		}
		// The key of a feature's scenario request answers nothing here, and the fix key answers no scenarios.
		f := r.typedIssue(intake.TypeFeature)
		fr, _ := r.sw.last(f.NodeID)
		d := good
		d.Key = fr.Key
		if _, err := r.svc.SubmitFix(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("a scenario key: err = %v", err)
		}
		fd := r.fixDraft(i)
		if _, err := r.svc.SubmitScenarios(t.Context(), intake.ScenarioDraft{NodeID: f.NodeID, RequestKey: fd.Key, Scenarios: goodScenarios()}); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("a fix key for scenarios: err = %v", err)
		}
		fd2 := intake.FixDraft{Key: fr.Key, Repo: f.Repo, Number: f.Number, NodeID: f.NodeID, Scenario: good.Scenario, Record: good.Record}
		if _, err := r.svc.SubmitFix(t.Context(), fd2); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("a fix record for a feature: err = %v", err)
		}
		// A task is no fix.
		tk := r.typedIssue(intake.TypeTask)
		td := good
		td.NodeID, td.Repo, td.Number = tk.NodeID, tk.Repo, tk.Number
		if _, err := r.svc.SubmitFix(t.Context(), td); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("a record for a task: err = %v", err)
		}
	})
	t.Run("an invalid draft", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.fixRecordingIssue()
		good := r.fixDraft(i)
		bad := map[string]func(d *intake.FixDraft){
			"both":           func(d *intake.FixDraft) { d.Ambiguous = "what?" },
			"neither":        func(d *intake.FixDraft) { d.Record, d.Scenario = nil, nil },
			"no scenario":    func(d *intake.FixDraft) { d.Scenario = nil },
			"no record":      func(d *intake.FixDraft) { d.Record = nil; d.Ambiguous = "" },
			"invalid record": func(d *intake.FixDraft) { rec := goodFixRecord(); rec.Correction = ""; d.Record = &rec },
			"non-ASCII reproducer path": func(d *intake.FixDraft) {
				rec := goodFixRecord()
				rec.Reproducer.Path = "svc/src/tötal_test.go"
				d.Record = &rec
			},
			"no deltas":         func(d *intake.FixDraft) { rec := goodFixRecord(); rec.Deltas = nil; d.Record = &rec },
			"invalid scenario":  func(d *intake.FixDraft) { sc := goodFixScenario(); sc.ID = "Bad"; d.Scenario = &sc },
			"long question":     func(d *intake.FixDraft) { d.Record, d.Scenario, d.Ambiguous = nil, nil, strings.Repeat("q", 4097) },
			"question with NUL": func(d *intake.FixDraft) { d.Record, d.Scenario, d.Ambiguous = nil, nil, "a\x00b" },
			"empty node":        func(d *intake.FixDraft) { d.NodeID = "" },
		}
		for name, mod := range bad {
			d := good
			mod(&d)
			if _, err := r.svc.SubmitFix(t.Context(), d); !errors.Is(err, intake.ErrInvalidDraft) {
				t.Errorf("%s: err = %v, want ErrInvalidDraft", name, err)
			}
		}
		if r.stateOf(i) != "fix-recording" {
			t.Errorf("state %s after invalid drafts", r.stateOf(i))
		}
	})
	t.Run("the policy moves to a refusal between the check and the commit", func(t *testing.T) {
		t.Parallel()
		eachStore(t, func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := fixRig(t, mk)
			i := r.fixRecordingIssue()
			d := r.fixDraft(i)
			r.pol.mu.Lock()
			r.pol.onTxGeneration = func() { r.pol.set(t, 2, svcContract, svcSwitchChild) }
			r.pol.mu.Unlock()
			calls := r.pol.calls
			rev, err := r.svc.SubmitFix(t.Context(), d)
			if err != nil || rev != "" {
				t.Fatalf("SubmitFix = %q, %v", rev, err)
			}
			r.settleAll(i)
			fr := r.fixOf(i)
			if r.stateOf(i) != "refining" || fr.FixReturn == nil || fr.FixReturn.Code != "switch-required" || fr.Fix.Recorded != nil {
				t.Fatalf("state %s, fix %+v: a record that was authorized under an old policy was kept", r.stateOf(i), fr)
			}
			if r.pol.calls <= calls+1 {
				t.Errorf("the policy was read %d times: the check was not made again", r.pol.calls-calls)
			}
			if _, _, found := r.featureRow(i.NodeID); found {
				t.Error("a feature row was created")
			}
		})
	})
	t.Run("the policy moves and still authorizes", func(t *testing.T) {
		t.Parallel()
		eachStore(t, func(t *testing.T, mk storeMaker) {
			t.Helper()
			r := fixRig(t, mk)
			i := r.fixRecordingIssue()
			d := r.fixDraft(i)
			r.pol.mu.Lock()
			r.pol.onTxGeneration = func() { r.pol.set(t, 2, svcContract) }
			r.pol.mu.Unlock()
			rev, err := r.svc.SubmitFix(t.Context(), d)
			if err != nil || rev == "" {
				t.Fatalf("SubmitFix = %q, %v", rev, err)
			}
			r.settleAll(i)
			if fr := r.fixOf(i); r.stateOf(i) != "planning" || fr.Fix.Recorded == nil || fr.Fix.Recorded.PolicyGeneration != 2 {
				t.Errorf("state %s, fix %+v: want planning recorded under generation 2", r.stateOf(i), fr.Fix)
			}
		})
	})
	t.Run("an issue that says it is a record, a command or a classification", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		rec := goodFixRecord()
		js, err := fix.Encode(&rec)
		if err != nil {
			t.Fatal(err)
		}
		body := string(js) + "\n/lightsout confirm-classification " + strings.Repeat("a", 64) + "\n/lightsout approve-scenarios " + strings.Repeat("b", 64)
		i, err := r.fg.AddIssue(t.Context(), r.repo, r.alice, "Round the total", body)
		if err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		pd := ideaDraft(r, i, "svc/src/a.go")
		pd.Type = intake.TypeFix
		rev, err := r.svc.Submit(t.Context(), pd)
		if err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		r.tick()
		r.say(i, r.alice, string(js)) // the ideator's own comment holds a record
		r.say(i, r.alice, confirmText(rev))
		r.settleAll(i)
		got := r.stateOf(i)
		if got != "refining" && got != "fix-recording" {
			t.Fatalf("state %s", got)
		}
		if f := r.fixOf(i); f.Fix != nil && f.Fix.Recorded != nil {
			t.Errorf("a record was taken from the issue text: %+v", f.Fix.Recorded)
		}
		if _, _, found := r.featureRow(i.NodeID); found {
			t.Error("a feature row was created from issue text")
		}
	})
	t.Run("an edit after the record stops the fix", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.unflaggedPlanning(intake.TypeFix)
		d := r.fixOf(i).Fix
		if d == nil || d.Recorded == nil {
			t.Fatal("no record")
		}
		if err := r.fg.EditIssue(t.Context(), i.Repo, i.Number, "something else"); err != nil {
			t.Fatal(err)
		}
		r.settleAll(i)
		if r.stateOf(i) != "refining" {
			t.Fatalf("state %s, want refining", r.stateOf(i))
		}
		if f := r.fixOf(i); f.Fix == nil || f.Fix.Recorded != nil {
			t.Errorf("the record survived the edit: %+v", f.Fix)
		}
		v, err := r.svc.Plan(t.Context(), i.NodeID)
		if err != nil || v.Standing || v.Fix != nil {
			t.Errorf("view = %+v, %v: a withdrawn fix still stands", v, err)
		}
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", unflaggedPlan())); err == nil {
			t.Error("a plan was accepted for a withdrawn fix")
		}
	})
	t.Run("the feature row cannot stand without the record", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.unflaggedPlanning(intake.TypeFix)
		// A feature row that names another record does not stand behind the issue row.
		frow, _, _ := r.featureRow(i.NodeID)
		var m map[string]any
		if err := json.Unmarshal(frow.Payload, &m); err != nil {
			t.Fatal(err)
		}
		m["fix_revision"] = strings.Repeat("0", 64)
		payload, _ := json.Marshal(m)
		frow.Payload = payload
		if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, frow, frow.Version, frow.CurrentRevision)
			return perr
		}); err != nil {
			t.Fatal(err)
		}
		v, err := r.svc.Plan(t.Context(), i.NodeID)
		if err != nil || v.Standing || v.Fix != nil {
			t.Errorf("view = %+v, %v", v, err)
		}
		if _, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", unflaggedPlan())); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("SubmitPlan: %v, want ErrStaleDraft", err)
		}
	})
}

func TestFix_NoHoldoutIntent(t *testing.T) { // INT-9, INT-17
	t.Parallel()
	eachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := fixRig(t, mk)
		i := r.unflaggedPlanning(intake.TypeFix)
		st, err := r.svc.Current(t.Context(), holdout.SuiteID{Repo: i.Repo, Issue: i.Number})
		if err != nil || st.Pending || st.Approved != "" || len(st.ScenarioIDs) != 0 {
			t.Errorf("Current = %+v, %v: a fix has no scenario intent", st, err)
		}
		rev, err := r.svc.SubmitPlan(t.Context(), r.planDraft(i, "", unflaggedPlan()))
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.svc.Handoff(t.Context(), i.NodeID)
		if err != nil || !res.Committed || res.Waiting {
			t.Fatalf("Handoff = %+v, %v", res, err)
		}
		if r.ho.calls != 0 {
			t.Errorf("the holdout was asked %d times for a fix", r.ho.calls)
		}
		w := r.com.refWrites(res.Ref)[0]
		var spec string
		paths := map[string]bool{}
		for _, f := range w.Files {
			paths[f.Path] = true
			if strings.HasSuffix(f.Path, "/fix.md") {
				spec = string(f.Data)
			}
		}
		key := specplan.IssueKey(i.Number)
		if !paths[".lightsout/specs/"+key+"/spec.md"] || !paths[".lightsout/specs/"+key+"/plan.json"] || !paths[specplan.FixSpecFile(i.Number)] || w.PlanRevision != rev {
			t.Errorf("files = %v", paths)
		}
		recorded := r.fixOf(i).Fix.Recorded.Revision
		for _, want := range []string{recorded, "svc/src/a_test.go", "TestTotalRoundsHalfUp", "rounds-half-up", "```json"} {
			if !strings.Contains(spec, want) {
				t.Errorf("the fix spec lacks %q:\n%s", want, spec)
			}
		}
	})
}

// legacyIssueRow and legacyFeatureRow are the payloads of the rows before WI-22, member for member. A row of a feature
// or a task must still decode under them, strictly: every new member is omitted when it is empty.
type legacyIssueRow struct {
	V                int               `json:"v"`
	State            string            `json:"state"`
	Ident            json.RawMessage   `json:"ident"`
	Ideator          json.RawMessage   `json:"ideator"`
	BindingGen       int               `json:"binding_gen"`
	Seq              int               `json:"seq"`
	InputDigest      string            `json:"input_digest"`
	TitleBodyDigest  string            `json:"title_body_digest"`
	RefineRequested  string            `json:"refine_requested"`
	RefineRound      int               `json:"refine_round"`
	AnsweredKey      string            `json:"answered_key"`
	PolicyGeneration int               `json:"policy_generation"`
	Proposal         json.RawMessage   `json:"proposal"`
	Refusal          json.RawMessage   `json:"refusal"`
	Classification   json.RawMessage   `json:"classification"`
	Split            json.RawMessage   `json:"split"`
	Parent           json.RawMessage   `json:"parent"`
	Scenarios        json.RawMessage   `json:"scenarios"`
	Feature          json.RawMessage   `json:"feature"`
	Receipts         []json.RawMessage `json:"receipts"`
}

type legacyFeatureRow struct {
	V                      int               `json:"v"`
	State                  string            `json:"state"`
	Repo                   string            `json:"repo"`
	Number                 int               `json:"number"`
	Kind                   string            `json:"kind"`
	Key                    string            `json:"key"`
	ClassificationRevision string            `json:"classification_revision"`
	ScenarioRevision       string            `json:"scenario_revision"`
	ScenarioIDs            []string          `json:"scenario_ids"`
	Round                  int               `json:"round"`
	PlanRequested          string            `json:"plan_requested"`
	AnsweredKey            string            `json:"answered_key"`
	Seq                    int               `json:"seq"`
	Plan                   json.RawMessage   `json:"plan"`
	PlanRevision           string            `json:"plan_revision"`
	Replans                int               `json:"replans"`
	Requests               []json.RawMessage `json:"requests"`
	Histories              []json.RawMessage `json:"histories"`
	Bindings               []json.RawMessage `json:"bindings"`
	Committed              json.RawMessage   `json:"committed"`
	Publishing             json.RawMessage   `json:"publishing"`
	LastBlocking           []string          `json:"last_blocking"`
	Escalation             json.RawMessage   `json:"escalation"`
}

func TestRowEncoding_FeatureAndTaskUnchanged(t *testing.T) { // NFR-5
	t.Parallel()
	r := newRig(t)
	feature, _ := r.featurePlanning()
	task := r.unflaggedPlanning(intake.TypeTask)
	for name, i := range map[string]forge.Issue{"feature": feature, "task": task} {
		irow, _ := r.mustRow(i)
		frow, _, ok := r.featureRow(i.NodeID)
		if !ok {
			t.Fatalf("%s: no feature row", name)
		}
		for _, member := range []string{`"fix"`, `"fix_return"`, `"fix_revision"`} {
			if strings.Contains(string(irow.Payload), member) || strings.Contains(string(frow.Payload), member) {
				t.Errorf("%s: a row holds %s", name, member)
			}
		}
		var il legacyIssueRow
		if err := decodeStrict(irow.Payload, &il); err != nil {
			t.Errorf("%s: the issue row does not decode under the old shape: %v", name, err)
		}
		var fl legacyFeatureRow
		if err := decodeStrict(frow.Payload, &fl); err != nil {
			t.Errorf("%s: the feature row does not decode under the old shape: %v", name, err)
		}
		if irow.SchemaVersion != 1 || frow.SchemaVersion != 1 {
			t.Errorf("%s: schema versions %d, %d: the payload version was bumped", name, irow.SchemaVersion, frow.SchemaVersion)
		}
	}
	// A fix row does hold the new members, and does not decode under the old shape: forward-only.
	fixed := r.unflaggedPlanning(intake.TypeFix)
	irow, _ := r.mustRow(fixed)
	var il legacyIssueRow
	if err := decodeStrict(irow.Payload, &il); err == nil {
		t.Error("a fix row decodes under the old shape")
	}
}

func decodeStrict(data []byte, v any) error {
	return jsonv2.Unmarshal(data, v, jsonv2.RejectUnknownMembers(true))
}

func TestRenderFixRecord_HostileClassNamesAreEscaped(t *testing.T) { // INT-17, SEC-1
	t.Parallel()
	rec, sc := goodFixRecord(), goodFixScenario()
	hostile := "x`\n## [a](http://evil) @user \u202e"
	got := intake.RenderFixRecord(&rec, &sc, strings.Repeat("a", 64), "rev`"+hostile,
		[]fix.ClassMatch{{Source: "dir/" + hostile + "/.factory.yaml", Class: hostile}})
	for _, bad := range []string{"\n## ", "](http", "\u202e"} {
		if strings.Contains(got, bad) {
			t.Errorf("the receipt holds %q unescaped:\n%s", bad, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "Authorized by class") && strings.Count(line, "`")%2 != 0 {
			t.Errorf("a class line has an unbalanced code span: %q", line)
		}
	}
}

func TestRenderFixRecord_ShowsEverythingWhole(t *testing.T) { // INT-17, SEC-1
	t.Parallel()
	rec, sc := goodFixRecord(), goodFixScenario()
	longCase := strings.Repeat("c", 400)
	longText := strings.Repeat("<", 1000)
	rec.Deltas[0].Case = longCase
	rec.Deltas[0].After = fix.Scalar{Kind: fix.KindString, Text: longText}
	rec.Reproducer.Name = "T" + strings.Repeat("n", 255)
	rec.Callers[0].Symbol = strings.Repeat("s", 256)
	got := intake.RenderFixRecord(&rec, &sc, strings.Repeat("a", 64), "", nil)
	if strings.Contains(got, "…") {
		t.Errorf("the receipt cuts a value:\n%s", got)
	}
	for name, want := range map[string]string{
		"case": longCase, "string scalar": strings.Repeat(`\x3c`, 1000), "reproducer name": rec.Reproducer.Name, "symbol": rec.Callers[0].Symbol,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the receipt does not hold the whole %s", name)
		}
	}
}

func TestRenderFixRefusal_AlwaysFitsAComment(t *testing.T) { // INT-17, INT-10
	t.Parallel()
	codes := []fix.Code{
		fix.CodeSwitchRequired, fix.CodeConflict, fix.CodeNoFixClass, fix.CodeProtectedPath, fix.CodeReproducerPath,
		fix.CodeOracleMismatch, fix.CodeOutsideClass,
	}
	re := &fix.RefusalError{}
	for _, c := range codes {
		r := fix.Refusal{Code: c, Total: 500, SourcesTotal: 100, Deltas: []int{0, 1, 2}}
		for i := range 20 {
			r.Paths = append(r.Paths, strings.Repeat("p", 1000)+strconv.Itoa(i))
		}
		for i := range 20 {
			r.Sources = append(r.Sources, strings.Repeat("s", 1000)+strconv.Itoa(i)+"/.factory.yaml")
		}
		re.Reasons = append(re.Reasons, r)
	}
	got := intake.RenderFixRefusal(re)
	if len(got) > intake.MaxCommentBytes {
		t.Fatalf("the refusal is %d bytes, over %d", len(got), intake.MaxCommentBytes)
	}
	for _, c := range codes {
		if !strings.Contains(got, "`"+string(c)+"`") {
			t.Errorf("the refusal does not name %s", c)
		}
	}
	if !strings.Contains(got, "more contracts not shown") || !strings.Contains(got, "more paths not shown") {
		t.Errorf("the refusal does not say how many were left out:\n%.2000s", got)
	}
}

// TestFix_ProposalAndAuthorizeAgreeOnOpenStacks runs the same policies through the proposal-time assessment and
// fix.Authorize: a fix is refused as no-fix-class at proposal time exactly when Authorize says no-fix-class.
func TestFix_ProposalAndAuthorizeAgreeOnOpenStacks(t *testing.T) { // INT-17, SEC-11
	t.Parallel()
	tests := []struct {
		name     string
		pol      []contractAt
		wantOpen bool
	}{
		{"an owner with a class", []contractAt{svcContract}, true},
		{"a child narrowing the class", []contractAt{svcContract, svcRoundingChild}, true},
		{"a silent owner", []contractAt{svcSilent}, false},
		{"an owner with an empty list", []contractAt{svcWith(svcNoClasses)}, false},
		{"a child with an empty list", []contractAt{svcContract, svcChildNoClasses}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.pol.set(t, 1, tt.pol...)
			i := r.opened(r.alice, "Round the total", "please")
			d := ideaDraft(r, i, "svc/src/a.go")
			d.Type = intake.TypeFix
			if _, err := r.svc.Submit(t.Context(), d); err != nil {
				t.Fatal(err)
			}
			r.deliver(i)
			_, st := r.mustRow(i)
			proposalOpen := st.State != "refused"
			if !proposalOpen && (st.Refusal == nil || st.Refusal.Reasons[0].Code != "no-fix-class") {
				t.Fatalf("state %s, refusal %+v", st.State, st.Refusal)
			}
			r.pol.mu.Lock()
			pol := r.pol.ap.Policy
			r.pol.mu.Unlock()
			eff, err := pol.Resolve([]string{"svc/src/a.go", fixReproducerPath})
			if err != nil {
				t.Fatal(err)
			}
			_, aerr := fix.Authorize(eff, fix.Approved{ID: strings.Repeat("a", 64), Repo: i.Repo, Issue: i.Number, Record: goodFixRecord()})
			var re *fix.RefusalError
			authorizeOpen := aerr == nil || (errors.As(aerr, &re) && !re.Has(fix.CodeNoFixClass))
			if proposalOpen != tt.wantOpen || authorizeOpen != tt.wantOpen {
				t.Errorf("proposal open = %v, Authorize open = %v (%v), want %v", proposalOpen, authorizeOpen, aerr, tt.wantOpen)
			}
		})
	}
}

// TestFix_DraftAnswersFromRequestAlone shows that QE needs nothing beyond the request it received: the draft carries
// the request's key and place and is recorded. INT-17
func TestFix_DraftAnswersFromRequestAlone(t *testing.T) { // INT-17
	t.Parallel()
	r := newRig(t)
	i := r.fixRecordingIssue()
	req, ok := r.sw.last(i.NodeID)
	if !ok || req.Kind != intake.ScenarioKindFix {
		t.Fatalf("no fix request: %+v", req)
	}
	rec, sc := goodFixRecord(), goodFixScenario()
	d := intake.FixDraft{Key: req.Key, Repo: req.Repo, Number: req.Number, NodeID: req.NodeID, Scenario: &sc, Record: &rec}
	rev, err := r.svc.SubmitFix(t.Context(), d)
	if err != nil || rev == "" {
		t.Fatalf("SubmitFix = %q, %v", rev, err)
	}
	if fr := r.fixOf(i); fr.Fix == nil || fr.Fix.Recorded == nil || fr.Fix.Recorded.Revision != rev {
		t.Errorf("fix row = %+v", fr.Fix)
	}
}

// backToFixRecording sends the issue back to refining with an ambiguity question and has the ideator propose and
// confirm the fix again, so QE is asked in a later round.
func (r *rig) backToFixRecording(i forge.Issue) {
	r.t.Helper()
	d := r.ambiguousDraft(i, "Which currency?")
	if _, err := r.svc.SubmitFix(r.t.Context(), d); err != nil {
		r.t.Fatal(err)
	}
	r.settleAll(i)
	r.tick()
	r.say(i, r.alice, "Use euros.")
	r.settleAll(i)
	nd := ideaDraft(r, i, "svc/src/a.go")
	nd.Type = intake.TypeFix
	rev, err := r.svc.Submit(r.t.Context(), nd)
	if err != nil {
		r.t.Fatalf("Submit: %v", err)
	}
	r.deliver(i)
	r.tick()
	r.say(i, r.alice, confirmText(rev))
	r.settleAll(i)
	if got := r.stateOf(i); got != "fix-recording" {
		r.t.Fatalf("state = %s, want fix-recording", got)
	}
}

func TestFix_StaleKeysAreRefused(t *testing.T) { // INT-17, SEC-11
	t.Parallel()
	t.Run("a key of a previous round", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.fixRecordingIssue()
		old := r.fixDraft(i)
		r.backToFixRecording(i)
		if _, err := r.svc.SubmitFix(t.Context(), old); !errors.Is(err, intake.ErrStaleDraft) {
			t.Fatalf("a draft of the previous round: err = %v, want ErrStaleDraft", err)
		}
		if got := r.stateOf(i); got != "fix-recording" {
			t.Errorf("state = %s", got)
		}
		if _, err := r.svc.SubmitFix(t.Context(), r.fixDraft(i)); err != nil {
			t.Errorf("the current request: %v", err)
		}
	})
	t.Run("a key from before a transfer", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.fixRecordingIssue()
		old := r.fixDraft(i)
		moved, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
		if err != nil {
			t.Fatal(err)
		}
		r.deliver(moved)
		r.deliver(moved)
		old.Repo, old.Number = moved.Repo, moved.Number
		if _, err := r.svc.SubmitFix(t.Context(), old); !errors.Is(err, intake.ErrStaleDraft) {
			t.Fatalf("a draft from before the transfer: err = %v, want ErrStaleDraft", err)
		}
	})
}

func TestFix_RefusalAuditBindsRevisionAndCodes(t *testing.T) { // SEC-10, NFR-5, INT-17
	t.Parallel()
	eachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := fixRig(t, mk)
		i := r.fixRecordingIssue()
		d := r.fixDraft(i)
		d.Record.Deltas[0].Field = "discount"
		_, before := r.mustRow(i)
		if before.Classification == nil {
			t.Fatal("no classification before the answer")
		}
		scenRev := specplan.ScenarioRevision(forgeName, i.NodeID, before.Seq+1, []specplan.Scenario{*d.Scenario})
		wantRev := fix.Revision(forgeName, i.NodeID, before.Seq+1, before.Classification.Revision, scenRev, d.Record)
		if rev, err := r.svc.SubmitFix(t.Context(), d); err != nil || rev != "" {
			t.Fatalf("SubmitFix = %q, %v", rev, err)
		}
		ts := r.transitions(i.NodeID)
		last := ts[len(ts)-1]
		if last.Target != "refining" || last.Attrs["basis"] != "fix-unauthorized" {
			t.Fatalf("last transition %s %v", last.Target, last.Attrs)
		}
		if last.Attrs["revision"] != wantRev || last.Attrs["refusal_codes"] != "outside-class" {
			t.Errorf("attrs = %v, want revision %q and refusal_codes outside-class", last.Attrs, wantRev)
		}
		if last.Attrs["policy_generation"] != "1" || last.Attrs["contract_revision"] == "" {
			t.Errorf("attrs = %v, want policy_generation 1 and a contract_revision", last.Attrs)
		}
	})
}
