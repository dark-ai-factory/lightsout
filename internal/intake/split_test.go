// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/store"
)

var update = flag.Bool("update", false, "rewrite golden files")

// flakyCreate wraps the fake as the forge and the locator, and makes creates go wrong: a create that is accepted and
// reported lost, one that is not accepted, and a lookup that does not see an accepted one until it is released.
type flakyCreate struct {
	intake.Forge
	fg *fake.Forge
	mu sync.Mutex
	// mode returns "", "ambiguous" (the forge creates the issue and the call errors) or "fail" (nothing is created).
	mode        func(key string) string
	hidden      map[string]bool
	posts       map[string]int
	afterCreate func(forge.Issue)
}

func newFlaky(mode func(key string) string) *flakyCreate {
	return &flakyCreate{mode: mode, hidden: map[string]bool{}, posts: map[string]int{}}
}

func (f *flakyCreate) wrap(opts *rigOpts) {
	opts.wrapForge = func(fg *fake.Forge) intake.Forge { f.Forge, f.fg = fg, fg; return f }
	opts.wrapLoc = func(*fake.Forge) intake.Locator { return f }
}

func (f *flakyCreate) CreateIssue(ctx context.Context, in forge.NewIssue, key string) (forge.Issue, error) {
	f.mu.Lock()
	f.posts[key]++
	mode := ""
	if f.mode != nil {
		mode = f.mode(key)
	}
	f.mu.Unlock()
	if mode == "fail" {
		return forge.Issue{}, errors.New("forge unavailable")
	}
	is, err := f.fg.CreateIssue(ctx, in, key)
	if err != nil {
		return is, err
	}
	if f.afterCreate != nil {
		f.afterCreate(is)
	}
	if mode == "ambiguous" {
		f.mu.Lock()
		f.hidden[key] = true
		f.mu.Unlock()
		return forge.Issue{}, errors.New("timeout after the forge accepted the issue")
	}
	return is, nil
}

func (f *flakyCreate) FindIssueByKey(ctx context.Context, repo forge.RepoID, key string) (forge.Issue, bool, error) {
	f.mu.Lock()
	hidden := f.hidden[key]
	f.mu.Unlock()
	if hidden {
		return forge.Issue{}, false, nil
	}
	return f.fg.FindIssueByKey(ctx, repo, key)
}

func (f *flakyCreate) release() {
	f.mu.Lock()
	f.hidden = map[string]bool{}
	f.mu.Unlock()
}

func (f *flakyCreate) totalPosts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, v := range f.posts {
		n += v
	}
	return n
}

// takeover replaces the service with a fresh one over the same store and forge, as a restarted factory is.
func (r *rig) takeover() {
	r.t.Helper()
	svc, err := intake.New(r.deps, r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	r.svc = svc
	r.wire(svc)
}

// decide posts the decision that keeps the given children of the split proposal and runs the loop.
func (r *rig) decide(i forge.Issue, rev string, kept ...int) {
	r.t.Helper()
	r.say(i, r.alice, decideText(rev, kept...))
}

func (r *rig) children(parent forge.Issue) []forge.Issue {
	r.t.Helper()
	cs, err := r.fg.ListSubIssues(r.t.Context(), parent.Repo, parent.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	return cs
}

func titles(is []forge.Issue) []string {
	var out []string
	for k := range is {
		out = append(out, is[k].Title)
	}
	slices.Sort(out)
	return out
}

func TestIntake_SplitCreatesKeptSubIssues(t *testing.T) { // INT-11
	t.Parallel()
	for _, native := range []bool{true, false} {
		name := "labels"
		if native {
			name = "native"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testSplitCreatesKeptSubIssues(t, native)
		})
	}
}

func testSplitCreatesKeptSubIssues(t *testing.T, native bool) { //nolint:gocognit // one scenario, checked on every child // INT-11
	t.Helper()
	r := newRig(t, func(o *rigOpts) { o.issueTypes = native })
	i := r.opened(r.alice, "Three things", "please")
	rev := r.proposeSplit(i, "First thing", "Second thing", "Third thing")
	if r.stateOf(i) != "proposed" {
		t.Fatalf("state = %s", r.stateOf(i))
	}
	r.decide(i, rev, 1, 3)
	r.settleAll(i)
	row, st := r.mustRow(i)
	if st.State != "split" || row.ApprovedRevision != rev || st.Split == nil || !slices.Equal(st.Split.Kept, []int{1, 3}) ||
		st.Split.Choice != intake.ChoiceDigest(rev, []int{1, 3}) {
		t.Fatalf("row = %+v, state = %+v", row, st)
	}
	kids := r.children(i)
	if got, want := titles(kids), []string{"First thing", "Third thing"}; !slices.Equal(got, want) {
		t.Fatalf("children = %v, want %v", got, want)
	}
	for _, c := range st.Split.Children {
		if c.Status != "linked" || c.Number == 0 || c.NodeID == "" || !strings.HasPrefix(c.Key, "lightsout-split-"+rev+"-") {
			t.Errorf("child %+v", c)
		}
	}
	for ki := range kids {
		k := kids[ki]
		if !strings.Contains(k.Body, "Split from #"+strconv.Itoa(i.Number)) || k.Author.ID != r.factory.ID || k.Parent != i.Number {
			t.Errorf("child %d: body %q author %s parent %d", k.Number, k.Body, k.Author.ID, k.Parent)
		}
		// A kept child is a feature (INT-11): the native type, or the label on a repository without native types.
		if native && k.Type != "feature" {
			t.Errorf("child %d: type = %q, want feature", k.Number, k.Type)
		}
		if !native && !has(k.Labels, "type:feature") {
			t.Errorf("child %d: labels = %v, want type:feature", k.Number, k.Labels)
		}
		_, cs, ok := r.rowOf(k.NodeID)
		if !ok {
			t.Fatalf("child %d has no row", k.Number)
		}
		if cs.State != "refining" || cs.Ideator == nil || cs.Ideator.ID != r.alice.ID || cs.Ideator.Basis != "split-parent" ||
			cs.BindingGen != 0 || cs.Parent == nil || cs.Parent.NodeID != i.NodeID || cs.Parent.Number != i.Number {
			t.Errorf("child row = %+v", cs)
		}
		if !has(r.labels(k), "lightsout:intake-refining") || r.ref.key(k) == "" {
			t.Errorf("child %d: labels %v, refinement key %q", k.Number, r.labels(k), r.ref.key(k))
		}
		ts := r.transitions(k.NodeID)
		if len(ts) != 1 || ts[0].Attrs["basis"] != "split-child" || ts[0].Attrs["from"] != "none" {
			t.Errorf("child transitions = %+v", ts)
		}
	}
	var got []string
	ts := r.transitions(i.NodeID)
	for ti := range ts {
		got = append(got, ts[ti].Attrs["from"]+">"+ts[ti].Target)
	}
	if want := []string{"none>refining", "refining>proposed", "proposed>splitting", "splitting>split"}; !slices.Equal(got, want) {
		t.Errorf("parent transitions = %v, want %v", got, want)
	}
	// Settled: nothing more is created or written.
	posts := len(r.children(i))
	r.settleAll(i)
	if len(r.children(i)) != posts {
		t.Error("another pass created more children")
	}
	r.wantNoDeadLetters()
}

func (r *refiner) key(i forge.Issue) string { return r.last(i.NodeID) }

func TestSplit_AmbiguousCreateSurvivesTakeover(t *testing.T) { //nolint:gocognit // one scenario per failure of the create // INT-11
	t.Parallel()
	t.Run("an unresolved create is not sent again", func(t *testing.T) {
		t.Parallel()
		fl := newFlaky(func(string) string { return "ambiguous" })
		r := newRig(t, fl.wrap)
		i := r.opened(r.alice, "Two things", "please")
		rev := r.proposeSplit(i, "First thing", "Second thing")
		r.decide(i, rev, 1)
		if got := fl.totalPosts(); got != 1 {
			t.Fatalf("%d creates, want 1", got)
		}
		_, st := r.mustRow(i)
		if st.State != "splitting" || st.Split.Children[0].Status != "sent" || st.Split.Children[0].SentAt.IsZero() {
			t.Fatalf("state = %+v", st)
		}
		// The child exists but its key is not visible yet. The child's own webhook arrives first: no row from arrival.
		kids := r.children(i)
		if len(kids) != 0 {
			t.Fatalf("a child is linked before it was identified: %v", titles(kids))
		}
		var child forge.Issue
		for n := 1; n < 20; n++ {
			if is, err := r.fg.GetIssue(t.Context(), r.repo, n); err == nil && is.Author.ID == r.factory.ID {
				child = is
			}
		}
		if child.NodeID == "" {
			t.Fatal("the forge took no issue")
		}
		r.deliver(child)
		if _, _, ok := r.rowOf(child.NodeID); ok {
			t.Fatal("a row was created from the child's own webhook")
		}
		// A restarted factory, a minute later and then past the settle time, still sends nothing.
		r.takeover()
		r.clock.Advance(time.Minute)
		r.deliver(i)
		if got := fl.totalPosts(); got != 1 {
			t.Fatalf("%d creates after the takeover, want still 1", got)
		}
		fl.release()
		r.clock.Advance(time.Hour)
		r.drain()
		r.deliver(i)
		if got := fl.totalPosts(); got != 1 {
			t.Errorf("%d creates after the lookup found it, want 1", got)
		}
		_, st = r.mustRow(i)
		kids = r.children(i)
		if st.State != "split" || len(kids) != 1 || kids[0].NodeID != child.NodeID || st.Split.Children[0].Status != "linked" {
			t.Fatalf("state = %+v, children %v", st, titles(kids))
		}
		if _, cs, ok := r.rowOf(child.NodeID); !ok || cs.Parent == nil || cs.Parent.NodeID != i.NodeID {
			t.Errorf("child row = %+v, %v", cs, ok)
		}
		r.wantNoDeadLetters()
	})
	t.Run("a create that settled with no issue is sent again, once", func(t *testing.T) {
		t.Parallel()
		sent := 0
		fl := newFlaky(func(string) string {
			sent++
			if sent == 1 {
				return "fail"
			}
			return ""
		})
		r := newRig(t, fl.wrap)
		i := r.opened(r.alice, "Two things", "please")
		rev := r.proposeSplit(i, "First thing", "Second thing")
		r.decide(i, rev, 2)
		if r.stateOf(i) != "splitting" || fl.totalPosts() != 1 {
			t.Fatalf("state %s, creates %d", r.stateOf(i), fl.totalPosts())
		}
		r.clock.Advance(5 * time.Minute)
		r.deliver(i)
		if fl.totalPosts() != 1 {
			t.Fatalf("a create was repeated before the attempt settled: %d", fl.totalPosts())
		}
		r.clock.Advance(20 * time.Minute)
		r.drain()
		r.deliver(i)
		if fl.totalPosts() != 2 || r.stateOf(i) != "split" || len(r.children(i)) != 1 {
			t.Errorf("creates %d, state %s, children %v", fl.totalPosts(), r.stateOf(i), titles(r.children(i)))
		}
	})
	t.Run("a child that is re-parented before linking is a conflict", func(t *testing.T) {
		t.Parallel()
		fl := newFlaky(nil)
		r := newRig(t, fl.wrap)
		umbrella := r.opened(r.bob, "Umbrella", "other work")
		fl.afterCreate = func(c forge.Issue) {
			if err := r.fg.AddSubIssue(t.Context(), c.Repo, umbrella.Number, c.Number); err != nil {
				t.Error(err)
			}
		}
		i := r.opened(r.alice, "Two things", "please")
		rev := r.proposeSplit(i, "First thing", "Second thing")
		r.decide(i, rev, 1)
		r.settleAll(i)
		_, st := r.mustRow(i)
		if st.State != "split" || st.Split.Children[0].Status != "link-conflict" {
			t.Fatalf("state = %+v", st)
		}
		kids, err := r.fg.ListSubIssues(t.Context(), umbrella.Repo, umbrella.Number)
		if err != nil || len(kids) != 1 || len(r.children(i)) != 0 {
			t.Errorf("the child was moved: umbrella children %v (%v), parent children %v", titles(kids), err, titles(r.children(i)))
		}
		var found bool
		for _, c := range r.factoryComments(i) {
			found = found || strings.Contains(c.Body, "did not link a child")
		}
		if !found {
			t.Error("no conflict receipt on the parent")
		}
	})
	t.Run("a failed child leaves the parent splitting", func(t *testing.T) {
		t.Parallel()
		var key2 string
		fl := newFlaky(func(key string) string {
			if strings.HasSuffix(key, "-2") {
				key2 = key
				return "fail"
			}
			return ""
		})
		r := newRig(t, fl.wrap)
		i := r.opened(r.alice, "Three things", "please")
		rev := r.proposeSplit(i, "First thing", "Second thing", "Third thing")
		r.decide(i, rev, 1, 2, 3)
		_, st := r.mustRow(i)
		if st.State != "splitting" || key2 == "" {
			t.Fatalf("state = %+v", st)
		}
		var status []string
		for _, c := range st.Split.Children {
			status = append(status, c.Status)
		}
		if want := []string{"linked", "sent", "linked"}; !slices.Equal(status, want) {
			t.Errorf("child statuses = %v, want %v", status, want)
		}
		if got := titles(r.children(i)); !slices.Equal(got, []string{"First thing", "Third thing"}) {
			t.Errorf("children = %v", got)
		}
	})
}

func TestIntake_SplitWrongChoiceDenied(t *testing.T) { // INT-11, SEC-10
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Two things", "please")
	rev := r.proposeSplit(i, "First thing", "Second thing")
	other := r.opened(r.alice, "Two things", "please")
	otherRev := r.proposeSplit(other, "First thing", "Second thing")
	tests := []struct {
		name, text, reason string
	}{
		{"another revision's choice", "/lightsout " + intake.VerbDecide + " " + rev + " " + intake.ChoiceDigest(otherRev, []int{1}), "wrong-choice"},
		{"a garbage choice", "/lightsout " + intake.VerbDecide + " " + rev + " " + strings.Repeat("f", 64), "wrong-choice"},
		{"a choice for children that do not exist", "/lightsout " + intake.VerbDecide + " " + rev + " " + intake.ChoiceDigest(rev, []int{1, 2, 3}), "wrong-choice"},
		{"the empty choice", "/lightsout " + intake.VerbDecide + " " + rev + " " + intake.ChoiceDigest(rev, nil), "wrong-choice"},
		{"a stale revision with a valid-looking choice", "/lightsout " + intake.VerbDecide + " " + otherRev + " " + intake.ChoiceDigest(otherRev, []int{1}), "stale"},
	}
	for _, tt := range tests {
		denials := len(r.denialReasons())
		r.say(i, r.alice, tt.text)
		r.wantDenied(tt.name, denials, tt.reason)
		es := r.entries(store.ChainDenial)
		last := es[len(es)-1]
		if tt.reason == "wrong-choice" && last.Attrs["target_choice"] != "" {
			t.Errorf("%s: target choice %q, want none when nothing matches", tt.name, last.Attrs["target_choice"])
		}
		if tt.reason == "wrong-choice" && last.Attrs["requested_choice"] == "" {
			t.Errorf("%s: the requested choice was not audited", tt.name)
		}
		if got := r.stateOf(i); got != "proposed" {
			t.Fatalf("%s: state = %s", tt.name, got)
		}
	}
	if len(r.children(i)) != 0 {
		t.Error("a child was created by a denied decision")
	}
	// The right choice for the right revision still works, and keeps exactly what it names.
	r.decide(i, rev, 2)
	r.settleAll(i)
	if got := titles(r.children(i)); !slices.Equal(got, []string{"Second thing"}) {
		t.Errorf("children = %v", got)
	}
}

var commandLine = regexp.MustCompile("(?m)^/lightsout decide-split [0-9a-f]{64} [0-9a-f]{64}$")

func TestSplit_RenderParseExecuteGolden(t *testing.T) { //nolint:gocognit // golden vectors, then every rendered command // INT-11, SEC-10
	t.Parallel()
	t.Run("golden digests", func(t *testing.T) {
		t.Parallel()
		comments := []forge.Comment{
			{ID: "10", Author: forge.Actor{Forge: "fake", ID: "a1"}, Body: "second", Edit: forge.EditOriginal, ContentVersion: "1"},
			{ID: "9", Author: forge.Actor{Forge: "fake", ID: "a1"}, Body: "first", Edit: forge.EditEdited, ContentVersion: "2"},
			{ID: "11", Author: forge.Actor{Forge: "fake", ID: "a2"}, Body: "someone else"},
			{ID: "12", Author: forge.Actor{Forge: "fake", ID: "a1"}, Body: "/lightsout confirm-classification " + strings.Repeat("a", 40)},
			{ID: "13", Author: forge.Actor{Forge: "fake", ID: "a1"}, Body: "via an app", ViaApp: "app-1"},
		}
		rev := intake.GoldenProposalRevision("fake", "I_1", 3, "split", "feature", "Ünï ✓ summary", []string{"b", "a", "b"},
			[]intake.GoldenRelated{{Number: 9, Relation: "conflict"}, {Number: 2, Relation: "duplicate"}},
			[]intake.GoldenChild{{Title: "One", Summary: "s1", Paths: []string{"p2", "p1"}}, {Title: "One", Summary: "s2", Paths: []string{"p3"}}})
		got := map[string]string{
			"proposal-revision":  rev,
			"choice-1":           intake.ChoiceDigest(rev, []int{1}),
			"choice-1-2":         intake.ChoiceDigest(rev, []int{1, 2}),
			"choice-2-1-sorted":  intake.ChoiceDigest(rev, []int{2, 1}),
			"pending-revision":   intake.GoldenPendingRevision("I_1", "fresh"),
			"receipt-marker":     intake.GoldenReceiptMarker("I_1", 3, "proposal", "content"),
			"input-digest":       intake.GoldenInputDigest("title", "body", comments, "fake", "a1"),
			"title-body-digest":  intake.GoldenTitleBodyDigest("title", "body"),
			"input-no-ideator-2": intake.GoldenInputDigest("title", "body", nil, "fake", "a1"),
		}
		if got["choice-2-1-sorted"] != got["choice-1-2"] {
			t.Error("the choice depends on the order of the indexes")
		}
		var b strings.Builder
		for _, k := range slices.Sorted(mapsKeys(got)) {
			fmt.Fprintf(&b, "%s %s\n", k, got[k])
		}
		const path = "testdata/digests.golden"
		if *update {
			if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(string(want), b.String()); diff != "" {
			t.Errorf("digests changed (-want +got); rerun with -update only if the change is intended:\n%s", diff)
		}
	})
	titlesIn := []string{"Same", "Same", "Ünï ✓ 日本語", "**bold** [link](http://x) @user #1 <b>"}
	build := func(t *testing.T) (*rig, forge.Issue, string) {
		t.Helper()
		r := newRig(t)
		i := r.opened(r.alice, "Four things", "please")
		d := splitDraft(r, i, titlesIn...)
		rev, err := r.svc.Submit(t.Context(), d)
		if err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		return r, i, rev
	}
	r0, i0, rev0 := build(t)
	body := r0.proposalComment(i0)
	cmds := commandLine.FindAllString(body, -1)
	if len(cmds) != 15 {
		t.Fatalf("%d decision commands in the proposal, want 15", len(cmds))
	}
	for _, bad := range []string{"@user", "<b>", "](http://x"} {
		if strings.Contains(body, bad) {
			t.Errorf("the proposal carries unescaped %q", bad)
		}
	}
	// Order: by subset size, then lexicographically.
	var order [][]int
	for _, c := range cmds {
		for _, s := range [][]int{{1}, {2}, {3}, {4}, {1, 2}, {1, 3}, {1, 4}, {2, 3}, {2, 4}, {3, 4}, {1, 2, 3}, {1, 2, 4}, {1, 3, 4}, {2, 3, 4}, {1, 2, 3, 4}} {
			if strings.HasSuffix(c, intake.ChoiceDigest(rev0, s)) {
				order = append(order, s)
			}
		}
	}
	if len(order) != 15 || !slices.IsSortedFunc(order, func(a, b []int) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return slices.Compare(a, b)
	}) {
		t.Fatalf("the choices are listed in the order %v", order)
	}
	g, err := loop.NewGrammar(map[string]bool{intake.VerbConfirm: false, intake.VerbDecide: true})
	if err != nil {
		t.Fatal(err)
	}
	for k, cmd := range cmds {
		t.Run(fmt.Sprintf("command %d", k), func(t *testing.T) {
			t.Parallel()
			parsed, code := g.Parse(cmd)
			if code != "" || parsed.Verb != intake.VerbDecide || parsed.Revision != rev0 {
				t.Fatalf("Parse(%q) = %+v, %q", cmd, parsed, code)
			}
			var kept []int
			for _, s := range order[k : k+1] {
				kept = s
			}
			if parsed.Choice != intake.ChoiceDigest(rev0, kept) {
				t.Fatalf("the choice of command %d is not the digest of %v", k, kept)
			}
			r, i, rev := build(t)
			if rev != rev0 {
				t.Fatalf("a fresh rig made revision %s, want %s", rev, rev0)
			}
			r.say(i, r.alice, cmd)
			r.settleAll(i)
			var want []string
			for _, idx := range kept {
				want = append(want, markdown.Escape(titlesIn[idx-1], 256))
			}
			slices.Sort(want)
			if got := titles(r.children(i)); !slices.Equal(got, want) {
				t.Errorf("children = %q, want %q", got, want)
			}
			if r.stateOf(i) != "split" || r.grants() != 1 {
				t.Errorf("state %s, grants %d", r.stateOf(i), r.grants())
			}
		})
	}
	t.Run("size bound", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Five things", "please")
		short := splitDraft(r, i, "a", "b", "c", "d", "e")
		for k := range short.Children {
			short.Children[k].Summary = strings.Repeat("x", 8<<10)
		}
		short.Summary = strings.Repeat("y", 8<<10)
		if _, err := r.svc.Submit(t.Context(), short); err != nil {
			t.Fatalf("a full-size split of five children: %v", err)
		}
		if n := len(r.mustReceipt(i)); n > 60000 {
			t.Errorf("the proposal is %d bytes", n)
		}
		r2 := newRig(t)
		i2 := r2.opened(r2.alice, "Five things", "please")
		long := splitDraft(r2, i2, strings.Repeat("[", 256), strings.Repeat("]", 256), strings.Repeat("(", 256), strings.Repeat("<", 256), strings.Repeat("@", 256))
		before, _ := r2.mustRow(i2)
		if _, err := r2.svc.Submit(t.Context(), long); !errors.Is(err, intake.ErrInvalidDraft) {
			t.Fatalf("a proposal over the comment limit: %v, want ErrInvalidDraft", err)
		}
		if after, _ := r2.mustRow(i2); after.Version != before.Version {
			t.Error("a draft that does not fit was recorded")
		}
	})
}

func mapsKeys(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func (r *rig) mustReceipt(i forge.Issue) string {
	r.t.Helper()
	_, st := r.mustRow(i)
	if len(st.Receipts) == 0 {
		r.t.Fatal("no receipts")
	}
	return st.Receipts[len(st.Receipts)-1].Body
}

var _ = audit.ActionDecision

func TestSubmit_KeptChildStaysFeature(t *testing.T) { // INT-11
	t.Parallel()
	r := newRig(t, func(o *rigOpts) { o.issueTypes = true })
	i := r.opened(r.alice, "Two things", "please")
	rev := r.proposeSplit(i, "First thing", "Second thing")
	r.decide(i, rev, 1, 2)
	r.settleAll(i)
	kids := r.children(i)
	if len(kids) != 2 {
		t.Fatalf("%d children, want 2", len(kids))
	}
	k := kids[0]
	r.deliver(k)
	before, _ := r.mustRow(k)
	for _, tc := range []struct {
		name string
		d    func() intake.Draft
	}{
		{"a task idea", func() intake.Draft { d := ideaDraft(r, k, "svc/src/a.go"); d.Type = intake.TypeTask; return d }},
		{"a fix idea", func() intake.Draft { d := ideaDraft(r, k, "svc/src/a.go"); d.Type = intake.TypeFix; return d }},
		{"a split", func() intake.Draft { return splitDraft(r, k, "One", "Two") }},
	} {
		if _, err := r.svc.Submit(t.Context(), tc.d()); !errors.Is(err, intake.ErrInvalidDraft) {
			t.Errorf("%s: err = %v, want ErrInvalidDraft", tc.name, err)
		}
		after, st := r.mustRow(k)
		if after.Version != before.Version || !slices.Equal(after.Payload, before.Payload) || st.State != "refining" {
			t.Errorf("%s: the row changed: %+v", tc.name, st)
		}
		if got := r.issue(k).Type; got != "feature" {
			t.Errorf("%s: forge type = %q, want feature", tc.name, got)
		}
	}
	// A feature idea is accepted and confirmed.
	crev := r.propose(k)
	r.say(k, r.alice, confirmText(crev))
	r.settleAll(k)
	_, st := r.mustRow(k)
	if st.State != "classified" || st.Classification == nil || st.Classification.Type != "feature" {
		t.Errorf("child state = %+v", st)
	}
	if got := r.issue(k).Type; got != "feature" {
		t.Errorf("forge type = %q, want feature", got)
	}
	r.wantNoDeadLetters()
}
