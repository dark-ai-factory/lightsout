// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

func TestIntake_ArrivalRecordsStateAndBindsAuthor(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	_, st := r.mustRow(i)
	if st.State != "refining" || st.BindingGen != 1 || st.Ideator == nil || st.Ideator.ID != r.alice.ID || st.Ideator.Forge != forgeName ||
		st.Ideator.Basis != "author" {
		t.Fatalf("state = %+v, want refining and bound to the author", st)
	}
	if st.Ident.Repo != string(r.repo) || st.Ident.Number != i.Number || st.InputDigest == "" || st.TitleBodyDigest == "" {
		t.Errorf("ident or digests = %+v", st)
	}
	if got := r.labels(i); !slices.Equal(got, []string{"lightsout:intake-refining"}) {
		t.Errorf("labels = %v, want the refining label", got)
	}
	if n := r.ref.calls(); n != 1 {
		t.Errorf("refinement requested %d times, want once", n)
	}
	if ts := r.transitions(i.NodeID); len(ts) != 1 || ts[0].Target != "refining" || ts[0].Attrs["basis"] != "arrival" ||
		ts[0].Attrs["ideator"] != forgeName+":"+r.alice.ID || ts[0].Attrs["binding_gen"] != "1" {
		t.Errorf("transitions = %+v", ts)
	}
	// The same issue again changes nothing: no write, no request, no audit.
	before, decisions := r.ref.calls(), r.head(store.ChainDecision).Seq
	r.settleAll(i)
	if r.ref.calls() != before || r.head(store.ChainDecision).Seq != decisions {
		t.Errorf("a second pass wrote: refinements %d -> %d, decisions %d -> %d", before, r.ref.calls(), decisions, r.head(store.ChainDecision).Seq)
	}
	// A person without enough access is not bound.
	low := r.opened(r.reader, "idea", "body")
	if _, st = r.mustRow(low); st.State != "awaiting-ideator" || st.Ideator != nil {
		t.Errorf("a reader's issue is %+v, want awaiting-ideator with no ideator", st)
	}
}

func TestIntake_RereadRefusesPullRequest(t *testing.T) { // INT-1, WI-12a
	t.Parallel()
	r := newRig(t)
	main, err := r.fg.ResolveRef(t.Context(), r.repo, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.SetRef(t.Context(), r.repo, "refs/heads/feature", main); err != nil {
		t.Fatal(err)
	}
	pr, err := r.fg.AddPullRequest(t.Context(), r.repo, r.alice, r.repo, "feature", "main")
	if err != nil {
		t.Fatal(err)
	}
	is := r.issue(forge.Issue{Repo: r.repo, Number: pr.Number})
	if !is.IsPullRequest {
		t.Fatal("not a pull request")
	}
	r.deliver(is)
	if _, _, ok := r.rowOf(is.NodeID); ok {
		t.Error("a row was written for a pull request")
	}
	if r.ref.calls() != 0 || len(r.factoryComments(is)) != 0 || len(r.issue(is).Labels) != 0 {
		t.Errorf("a pull request was acted on: refinements %d, labels %v", r.ref.calls(), r.issue(is).Labels)
	}
	if !strings.Contains(r.logs.String(), "intake_refused_pull_request") {
		t.Error("no refusal in the log")
	}
	// The same through the comment path: a command on the pull request is refused with nothing audited.
	r.say(is, r.alice, "/lightsout "+intake.VerbConfirm+" "+strings.Repeat("a", 40))
	if r.head(store.ChainDenial).Seq != 0 || r.head(store.ChainDecision).Seq != 0 {
		t.Error("a command on a pull request was audited")
	}
}

func TestIntake_BotOpenedIssueAwaitsIdeator(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.robot, "bot idea", "from a bot")
	_, st := r.mustRow(i)
	if st.State != "awaiting-ideator" || st.Ideator != nil || st.BindingGen != 0 {
		t.Fatalf("state = %+v, want awaiting-ideator and nobody bound", st)
	}
	if r.ref.calls() != 0 {
		t.Error("a refinement was requested with nobody to answer to")
	}
	if got := r.labels(i); !slices.Equal(got, []string{"lightsout:intake-awaiting-ideator"}) {
		t.Errorf("labels = %v", got)
	}
	// The factory's own issues enter only through a parent: no row from arrival.
	own, err := r.fg.CreateIssue(t.Context(), forge.NewIssue{Repo: r.repo, Title: "t", Body: "b"}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	r.deliver(own)
	if _, _, ok := r.rowOf(own.NodeID); ok {
		t.Error("a row was created for an issue the factory authored")
	}
}

func TestIntake_ConfirmClassificationSetsType(t *testing.T) { //nolint:gocognit // one scenario per type and type mechanism // INT-3
	t.Parallel()
	kinds := []struct{ idea, want string }{
		{intake.TypeFeature, "feature"},
		{intake.TypeTask, "task"},
		{intake.TypeFix, "bug"}, // a fix is recorded as a bug
	}
	for _, k := range kinds {
		for _, native := range []bool{true, false} {
			mech := "labels"
			if native {
				mech = "native"
			}
			t.Run(k.idea+"/"+mech, func(t *testing.T) {
				t.Parallel()
				r := newRig(t, func(o *rigOpts) { o.issueTypes = native })
				i := r.opened(r.alice, "Add a widget", "please")
				d := ideaDraft(r, i, "svc/src/a.go")
				d.Type = k.idea
				rev, err := r.svc.Submit(t.Context(), d)
				if err != nil {
					t.Fatalf("Submit: %v", err)
				}
				r.deliver(i)
				if r.stateOf(i) != "proposed" {
					t.Fatalf("state = %s", r.stateOf(i))
				}
				r.say(i, r.alice, confirmText(rev))
				r.settleAll(i)
				row, st := r.mustRow(i)
				wantState := "planning"
				switch k.idea {
				case "feature":
					wantState = "scenarios"
				case "fix":
					wantState = "fix-recording" // QE records the fix, and there is no approval after it (INT-17)
				}
				if st.State != wantState || row.ApprovedRevision != rev || row.CurrentRevision != "" || st.Classification == nil ||
					st.Classification.Type != k.idea {
					t.Fatalf("row = %+v, state = %+v", row, st)
				}
				got := r.issue(i)
				if native && got.Type != forge.IssueType(k.want) {
					t.Errorf("type = %q, want %s", got.Type, k.want)
				}
				if !native {
					var typed []string
					for _, l := range got.Labels {
						if strings.HasPrefix(l, "type:") {
							typed = append(typed, l)
						}
					}
					if !slices.Equal(typed, []string{"type:" + k.want}) {
						t.Errorf("type labels = %v, want exactly type:%s", typed, k.want)
					}
				}
				if !has(got.Labels, "lightsout:intake-"+wantState) || has(got.Labels, "lightsout:intake-proposed") {
					t.Errorf("labels = %v", got.Labels)
				}
				if r.grants() != 1 {
					t.Errorf("grants = %d", r.grants())
				}
				// The decision receipt names the person, the operation and the revision.
				var found bool
				for _, c := range r.factoryComments(i) {
					if strings.Contains(c.Body, "recorded a decision") && strings.Contains(c.Body, rev) && strings.Contains(c.Body, "confirm-classification") &&
						strings.Contains(c.Body, forgeName+":"+r.alice.ID) {
						found = true
					}
				}
				if !found {
					t.Errorf("no decision receipt in %d factory comments", len(r.factoryComments(i)))
				}
			})
		}
	}
}

func TestIntake_NoTypeBeforeConfirmation(t *testing.T) { // INT-3
	t.Parallel()
	r := newRig(t, func(o *rigOpts) { o.issueTypes = true })
	i := r.opened(r.alice, "Add a widget", "please")
	rev := r.propose(i)
	r.say(i, r.alice, "sounds right")
	r.settleAll(i)
	got := r.issue(i)
	if got.Type != "" {
		t.Errorf("type %q was set before confirmation", got.Type)
	}
	for _, l := range got.Labels {
		if strings.HasPrefix(strings.ToLower(l), "type:") {
			t.Errorf("label %q was set before confirmation", l)
		}
	}
	// A stale confirm does not set it either.
	r.say(i, r.alice, confirmText(rev))
	r.settleAll(i)
	if got = r.issue(i); got.Type != "" || r.grants() != 0 {
		t.Errorf("type %q, grants %d after a stale confirm", got.Type, r.grants())
	}
}

var (
	// WI-19: the activator is the policy source the service is wired to (INT-12).
	_ intake.Policies    = (*activation.Activator)(nil)
	_                    = cmp.Diff
	_                    = audit.ActionDecision
	_ loop.IssueRereader = (*intake.Service)(nil)
)

func TestNew_RejectsBadDepsAndConfig(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	tests := []struct {
		name string
		deps func(d *intake.Deps)
		cfg  func(c *intake.Config)
	}{
		{"nil forge", func(d *intake.Deps) { d.Forge = nil }, nil},
		{"nil locator", func(d *intake.Deps) { d.Locator = nil }, nil},
		{"nil store", func(d *intake.Deps) { d.Store = nil }, nil},
		{"nil policies", func(d *intake.Deps) { d.Policies = nil }, nil},
		{"nil refiner", func(d *intake.Deps) { d.Refiner = nil }, nil},
		{"nil denials", func(d *intake.Deps) { d.Denials = nil }, nil},
		{"nil clock", func(d *intake.Deps) { d.Now = nil }, nil},
		{"nil logger", func(d *intake.Deps) { d.Logger = nil }, nil},
		{"no forge name", nil, func(c *intake.Config) { c.Forge = "" }},
		{"no factory actor", nil, func(c *intake.Config) { c.FactoryActor = forge.Actor{} }},
		{"no build version", nil, func(c *intake.Config) { c.BuildVersion = "" }},
		{"short refine secret", nil, func(c *intake.Config) { c.RefineKeySecret = []byte("short") }},
		{"too many children", nil, func(c *intake.Config) { c.MaxChildren = 6 }},
		{"negative settle", nil, func(c *intake.Config) { c.CreateSettle = -1 }},
		{"bad authz config", nil, func(c *intake.Config) { c.Authz.InstallID = "" }},
	}
	for _, tt := range tests {
		d, c := r.deps, r.cfg
		if tt.deps != nil {
			tt.deps(&d)
		}
		if tt.cfg != nil {
			tt.cfg(&c)
		}
		if _, err := intake.New(d, c); err == nil {
			t.Errorf("%s: New accepted it", tt.name)
		}
	}
	if _, err := intake.New(r.deps, r.cfg); err != nil {
		t.Fatalf("New: %v", err)
	}
}
