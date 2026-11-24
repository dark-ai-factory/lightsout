// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/markdown"
)

// forbidSrc is a policy that forbids svc/src, which the default proposals change.
var forbidSrc = contractAt{dir: "svc", yaml: "paths:\n  writable: ['src/**']\n  forbidden: ['src/**']\n"}

func (p *policies) hookTx(fn func()) {
	p.mu.Lock()
	p.onTxGeneration = fn
	p.mu.Unlock()
}

// ---- refinement rounds and answered requests ----

func TestIntake_RefineKeyIsNewForEveryRound(t *testing.T) { // INT-1, INT-12
	t.Parallel()
	t.Run("an unrelated policy activation", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		k1 := r.key(i)
		rev := r.propose(i)
		r.pol.set(t, 2, svcContract) // the same contract, activated again
		r.deliver(i)
		if got := r.stateOf(i); got != "refining" {
			t.Fatalf("state = %s, want refining", got)
		}
		k2 := r.key(i)
		if k1 == "" || k2 == k1 {
			t.Fatalf("keys %q then %q: the second round must ask under a new key", k1, k2)
		}
		if r.ref.calls() != 2 {
			t.Errorf("%d refinement requests, want 2", r.ref.calls())
		}
		// The answer to the first request is stale now, whatever it carries.
		old := ideaDraft(r, i, "svc/src/a.go")
		old.RequestKey = k1
		if _, err := r.svc.Submit(t.Context(), old); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("Submit with the old key = %v, want ErrStaleDraft", err)
		}
		// The old confirm is stale too, and a new proposal has a new revision.
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev))
		r.wantDenied("confirm of the first round", denials, "stale")
		if rev2 := r.propose(i); rev2 == rev {
			t.Error("the second round's proposal has the first one's revision")
		}
	})
	t.Run("close and reopen", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		k1 := r.key(i)
		r.propose(i)
		if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueClosed); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueOpen); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		if got := r.stateOf(i); got != "refining" {
			t.Fatalf("state = %s, want refining", got)
		}
		if k2 := r.key(i); k2 == k1 {
			t.Errorf("the reopened issue was asked under the old key %q", k1)
		}
	})
	t.Run("a failed request is retried under its own key", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.ref.setErr(errors.New("refiner unavailable"))
		i := r.opened(r.alice, "Add a widget", "please")
		r.later()
		if r.ref.calls() != 0 {
			t.Fatalf("%d requests recorded while the refiner was failing", r.ref.calls())
		}
		r.ref.setErr(nil)
		r.later()
		r.later()
		if r.ref.calls() != 1 || r.ref.reqs[0].Round != 0 {
			t.Fatalf("requests = %+v, want one, of round 0: a retry is not a new round", r.ref.reqs)
		}
		if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go")); err != nil {
			t.Errorf("Submit = %v", err)
		}
	})
}

func (r *refiner) setErr(err error) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
}

func TestSubmit_QuestionsAnsweredOnce(t *testing.T) { // INT-1, INT-2
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	key := r.key(i)
	q := intake.Draft{NodeID: i.NodeID, RequestKey: key, Kind: intake.DraftQuestions, Questions: []string{"Which widget?"}}
	if rev, err := r.svc.Submit(t.Context(), q); err != nil || rev != "" {
		t.Fatalf("Submit = %q, %v", rev, err)
	}
	if _, err := r.svc.Submit(t.Context(), q); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("the same questions again = %v, want ErrStaleDraft", err)
	}
	if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go")); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("an idea for the key that was answered with questions = %v, want ErrStaleDraft", err)
	}
	r.deliver(i)
	asks := 0
	for _, c := range r.factoryComments(i) {
		if strings.Contains(c.Body, "needs more information") {
			asks++
		}
	}
	if asks != 1 {
		t.Errorf("%d questions comments, want exactly one", asks)
	}
	answered := 0
	for _, e := range r.transitions(i.NodeID) {
		if e.Attrs["basis"] == "questions" {
			answered++
		}
	}
	if answered != 1 {
		t.Errorf("%d audited question transitions, want 1", answered)
	}
	if r.stateOf(i) != "refining" || r.ref.calls() != 1 {
		t.Errorf("state %s, %d requests: the answered request must stay as it was", r.stateOf(i), r.ref.calls())
	}
	// The ideator's reply changes the input: a new round, a new key, and that key is answerable.
	r.say(i, r.alice, "The blue widget")
	if r.key(i) == key {
		t.Fatal("the reply did not start a new round")
	}
	if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go")); err != nil {
		t.Errorf("Submit for the new round = %v", err)
	}
}

// ---- type labels ----

func TestIntake_StrayTypeLabelIsRemoved(t *testing.T) { // INT-3
	t.Parallel()
	t.Run("native types", func(t *testing.T) {
		t.Parallel()
		cf := &countingForge{}
		r := newRig(t, withCounting(cf), func(o *rigOpts) { o.issueTypes = true })
		i := r.opened(r.alice, "Add a widget", "please")
		if err := r.fg.AddLabels(t.Context(), i.Repo, i.Number, "type:feature"); err != nil {
			t.Fatal(err)
		}
		rev := r.propose(i)
		r.say(i, r.alice, confirmText(rev))
		r.settleAll(i)
		got := r.issue(i)
		if got.Type != "feature" || has(got.Labels, "type:feature") {
			t.Errorf("type %q, labels %v: want the native type and no type label", got.Type, got.Labels)
		}
		writes := cf.total()
		r.settleAll(i)
		if cf.total() != writes || cf.get("SetIssueType") != 1 {
			t.Errorf("a settled issue was written to: %d -> %d writes, %d SetIssueType calls", writes, cf.total(), cf.get("SetIssueType"))
		}
	})
	t.Run("label fallback", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		if err := r.fg.AddLabels(t.Context(), i.Repo, i.Number, "type:bug", "type:security"); err != nil {
			t.Fatal(err)
		}
		rev := r.propose(i)
		r.say(i, r.alice, confirmText(rev))
		r.settleAll(i)
		got := r.labels(i)
		if !has(got, "type:feature") || has(got, "type:bug") {
			t.Errorf("labels = %v, want type:feature and no type:bug", got)
		}
		r.settleAll(i)
		if again := r.labels(i); !slices.Equal(again, got) {
			t.Errorf("labels moved on a settled issue: %v -> %v", got, again)
		}
	})
}

// ---- split proposal ----

func TestIntake_SplitProposalShowsPathsAndSummaries(t *testing.T) { // INT-2, INT-11
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Two things", "please")
	long := strings.TrimSpace(strings.Repeat("A long sentence about the first child. ", 40)) // over 400 bytes
	d := splitDraft(r, i, "First", "Second")
	d.AffectedPaths = []string{"svc/docs/guide.md"}
	d.Children[0].Summary = long
	d.Children[0].AffectedPaths = []string{"svc/src/one.go", "svc/src/two.go"}
	d.Children[1].AffectedPaths = []string{"svc/api/three.go"}
	if _, err := r.svc.Submit(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	body := r.proposalComment(i)
	for _, want := range []string{
		markdown.Code("svc/docs/guide.md", 1200), markdown.Code("svc/src/one.go", 1200), markdown.Code("svc/src/two.go", 1200),
		markdown.Code("svc/api/three.go", 1200), markdown.Escape(long, 30000), markdown.Escape("child 2", 30000),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the split proposal lacks %q:\n%s", want, body)
		}
	}
}

// ---- refusals ----

func TestIntake_RefusalSurvivesPolicyChanges(t *testing.T) { // INT-12
	t.Parallel()
	t.Run("multi-repo is carried over", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		d := ideaDraft(r, i, "svc/src/a.go")
		d.OtherRepos = []string{"acme/other"}
		if _, err := r.svc.Submit(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		_, before := r.mustRow(i)
		if before.State != "refused" || before.Refusal == nil || len(before.Refusal.Reasons) != 1 || before.Refusal.Reasons[0].Code != "multi-repo" {
			t.Fatalf("state = %+v, want refused for multi-repo", before)
		}
		comments := len(r.factoryComments(i))
		r.pol.set(t, 2, svcContract) // an unrelated activation
		r.deliver(i)
		_, st := r.mustRow(i)
		if st.State != "refused" || st.Refusal == nil || len(st.Refusal.Reasons) != 1 || st.Refusal.Reasons[0].Code != "multi-repo" {
			t.Fatalf("state = %+v, want still refused for multi-repo", st)
		}
		if st.Seq != before.Seq || len(r.factoryComments(i)) != comments {
			t.Errorf("seq %d -> %d, comments %d -> %d: the same refusal is not a new one", before.Seq, st.Seq, comments, len(r.factoryComments(i)))
		}
	})
	t.Run("the same reasons under a new generation are no new refusal", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/locked/x.go")); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		_, before := r.mustRow(i)
		if before.State != "refused" {
			t.Fatalf("state = %s", before.State)
		}
		comments := len(r.factoryComments(i))
		r.pol.set(t, 2, svcContract)
		r.deliver(i)
		r.deliver(i)
		_, st := r.mustRow(i)
		if st.State != "refused" || st.Seq != before.Seq || st.PolicyGen != 2 || len(r.factoryComments(i)) != comments {
			t.Errorf("state %s seq %d -> %d generation %d, comments %d -> %d: want the same refusal, kept", st.State, before.Seq, st.Seq,
				st.PolicyGen, comments, len(r.factoryComments(i)))
		}
	})
}

func TestIntake_RefusalFitsAComment(t *testing.T) { // INT-12
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Three kinds of trouble", "please")
	// Each child names 30 long paths under one reason: no contract, forbidden and not writable.
	d := splitDraft(r, i, "A", "B", "C")
	for k, prefix := range []string{"other/", "svc/locked/", "svc/other/"} {
		d.Children[k].AffectedPaths = nil
		for n := range 30 {
			p := longPaths(t, 1, 900+n)[0] // valid segments of at most 255 bytes
			d.Children[k].AffectedPaths = append(d.Children[k].AffectedPaths, prefix+strings.TrimPrefix(p, "svc/src/"))
		}
	}
	if _, err := r.svc.Submit(t.Context(), d); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	r.deliver(i)
	_, st := r.mustRow(i)
	if st.State != "refused" || st.Refusal == nil {
		t.Fatalf("state = %+v, want refused", st)
	}
	var body string
	for _, c := range r.factoryComments(i) {
		if strings.Contains(c.Body, "can not take this idea") {
			body = c.Body
		}
	}
	if body == "" {
		t.Fatal("no refusal comment")
	}
	if len(body) > 60000 {
		t.Errorf("the refusal comment is %d bytes, over 60000", len(body))
	}
	for _, code := range []string{"no-contract", "forbidden-paths", "not-writable"} {
		if !strings.Contains(body, code) {
			t.Errorf("the refusal does not name %s", code)
		}
	}
	if !strings.Contains(body, "more paths not shown") {
		t.Error("the refusal does not say that paths were left out")
	}
}

// ---- receipts ----

// postFails makes comment posts fail: with a rate limit, or with an error.
type postFails struct {
	intake.Forge
	mu    sync.Mutex
	after time.Duration
	err   error
}

func (p *postFails) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	p.mu.Lock()
	after, err := p.after, p.err
	p.mu.Unlock()
	if after > 0 {
		return forge.Comment{}, &forge.RateLimitError{RetryAfter: after}
	}
	if err != nil {
		return forge.Comment{}, err
	}
	return p.Forge.CreateComment(ctx, repo, issue, body)
}

func (p *postFails) set(after time.Duration, err error) {
	p.mu.Lock()
	p.after, p.err = after, err
	p.mu.Unlock()
}

func TestSync_FailedReceiptPostWaitsForTheForge(t *testing.T) { // NFR-5
	t.Parallel()
	pf := &postFails{}
	r := newRig(t, func(o *rigOpts) { o.wrapForge = func(f *fake.Forge) intake.Forge { pf.Forge = f; return pf } })
	i := r.opened(r.alice, "Add a widget", "please")
	if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go")); err != nil {
		t.Fatal(err)
	}
	self := loop.IssueSubject(forgeName, i.Repo, i.Number)
	sub0, _ := r.subject(self)
	const wait = 7 * time.Minute
	pf.set(wait, nil)
	fn, err := r.svc.RereadIssue(t.Context(), i.Repo, i.Number)
	var re *loop.RetryError
	if !errors.As(err, &re) || re.After != wait || !re.Deferred || fn != nil {
		t.Fatalf("RereadIssue = %v, %v: want a deferred RetryError after %s", fn != nil, err, wait)
	}
	if _, st := r.mustRow(i); len(st.Receipts) != 1 || st.Receipts[0].Done {
		t.Errorf("receipts = %+v, want one that is still pending", st.Receipts)
	}
	if sub1, _ := r.subject(self); sub1.Wanted != sub0.Wanted || sub1.Outstanding != sub0.Outstanding {
		t.Errorf("subject %+v -> %+v: a failed post must not start a re-read of its own", sub0, sub1)
	}
	// Any other failure is returned as it is, for the loop's own failure path.
	pf.set(0, errors.New("forge unavailable"))
	if _, err = r.svc.RereadIssue(t.Context(), i.Repo, i.Number); err == nil || errors.As(err, &re) {
		t.Errorf("RereadIssue = %v, want a plain error", err)
	}
	// The forge recovers: the receipt is posted once.
	pf.set(0, nil)
	r.deliver(i)
	r.later()
	if n := len(r.factoryComments(i)); n != 1 {
		t.Fatalf("%d factory comments, want the receipt once", n)
	}
	if _, st := r.mustRow(i); !st.Receipts[0].Done {
		t.Errorf("receipts = %+v", st.Receipts)
	}
}

// ---- split children ----

// plantedLocator answers every lookup with an issue somebody else wrote.
type plantedLocator struct {
	intake.Locator
	mu    sync.Mutex
	issue *forge.Issue
}

func (p *plantedLocator) FindIssueByKey(ctx context.Context, repo forge.RepoID, key string) (forge.Issue, bool, error) {
	p.mu.Lock()
	is := p.issue
	p.mu.Unlock()
	if is != nil {
		return *is, true, nil
	}
	return p.Locator.FindIssueByKey(ctx, repo, key)
}

func TestSplit_PlantedChildIsNeverAdopted(t *testing.T) { // SEC-11, INT-11
	t.Parallel()
	fl := newFlaky(func(string) string { return "fail" })
	pl := &plantedLocator{}
	r := newRig(t, fl.wrap, func(o *rigOpts) {
		o.wrapLoc = func(fg *fake.Forge) intake.Locator { pl.Locator = fg; return pl }
	})
	i := r.opened(r.alice, "Two things", "please")
	rev := r.proposeSplit(i, "First", "Second")
	r.decide(i, rev, 1)
	// The create failed. A reader copies the child's key into an issue of their own.
	planted, err := r.fg.AddIssue(t.Context(), r.repo, r.reader, "First", "Split from the parent, honest")
	if err != nil {
		t.Fatal(err)
	}
	pl.mu.Lock()
	pl.issue = &planted
	pl.mu.Unlock()
	r.later()
	r.later()
	_, st := r.mustRow(i)
	if st.Split == nil || len(st.Split.Children) != 1 || st.Split.Children[0].Status != "link-conflict" || st.Split.Children[0].NodeID != "" {
		t.Fatalf("split = %+v, want the child in link-conflict and nothing adopted", st.Split)
	}
	if _, _, ok := r.rowOf(planted.NodeID); ok {
		t.Error("a row was created for the planted issue")
	}
	if kids := r.children(i); len(kids) != 0 {
		t.Errorf("sub-issues = %v, want none linked", titles(kids))
	}
	if got := r.issue(planted); got.Parent != 0 {
		t.Errorf("the planted issue was linked under %d", got.Parent)
	}
	conflict := false
	for _, c := range r.factoryComments(i) {
		conflict = conflict || strings.Contains(c.Body, "did not link a child")
	}
	if !conflict {
		t.Error("no conflict receipt on the parent")
	}
	// Closing and reopening it later starts no refinement: its author has no write access.
	if err = r.fg.SetIssueState(t.Context(), planted.Repo, planted.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.deliver(planted)
	if err = r.fg.SetIssueState(t.Context(), planted.Repo, planted.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	r.deliver(planted)
	if r.ref.last(planted.NodeID) != "" || r.stateOf(planted) == "refining" {
		t.Errorf("the planted issue is %s, refinement %q", r.stateOf(planted), r.ref.last(planted.NodeID))
	}
}

func TestSubmit_ChildTitleMustFitOnceEscaped(t *testing.T) { // INT-11
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Two things", "please")
	hostile := strings.Repeat("@<>&`[]()|*~!", 20)[:256]
	if _, err := r.svc.Submit(t.Context(), splitDraft(r, i, hostile, "Second")); !errors.Is(err, intake.ErrInvalidDraft) {
		t.Fatalf("Submit with a title that escapes to far more than 256 bytes = %v, want ErrInvalidDraft", err)
	}
	fits := strings.Repeat("a", 256)
	if markdown.Escape(fits, 256) != fits {
		t.Fatal("the test title is changed by escaping")
	}
	rev, err := r.svc.Submit(t.Context(), splitDraft(r, i, fits, "Second"))
	if err != nil {
		t.Fatalf("Submit = %v", err)
	}
	r.deliver(i)
	r.decide(i, rev, 1, 2)
	r.settleAll(i)
	if got, want := titles(r.children(i)), []string{"Second", fits}; !slices.Equal(got, want) {
		t.Errorf("created titles = %q, want %q", got, want)
	}
}

// ---- authority of a command ----

func TestIntake_PendingRevisionIsDeniedAndAudited(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	// The input digest, and so the pending revision, can be worked out by anyone who reads the issue.
	c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, "placeholder")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.DeleteComment(t.Context(), c.Repo, c.ID); err != nil {
		t.Fatal(err)
	}
	cs, err := r.fg.ListComments(t.Context(), i.Repo, i.Number)
	if err != nil {
		t.Fatal(err)
	}
	pending := intake.GoldenPendingRevision(i.NodeID, intake.GoldenInputDigest(i.Title, i.Body, cs, forgeName, r.alice.ID))
	row0, st0 := r.mustRow(i)
	if st0.State != "refining" {
		t.Fatalf("state = %s", st0.State)
	}
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(pending))
	r.wantDenied("confirm of the pending revision", denials, "stale")
	row1, st1 := r.mustRow(i)
	if row1.Version != row0.Version || st1.State != "refining" || r.grants() != 0 {
		t.Errorf("the row moved: %+v -> %+v", st0, st1)
	}
}

func TestIntake_ApprovalDroppedWithTheAuthority(t *testing.T) { // NFR-5
	t.Parallel()
	t.Run("an edit", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		r.say(i, r.alice, confirmText(rev))
		r.settleAll(i)
		if row, st := r.mustRow(i); st.State != "classified" || row.ApprovedRevision != rev {
			t.Fatalf("state %s, approved %q", st.State, row.ApprovedRevision)
		}
		if err := r.fg.EditIssue(t.Context(), i.Repo, i.Number, "something else"); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		if row, st := r.mustRow(i); st.State != "refining" || row.ApprovedRevision != "" {
			t.Errorf("state %s, approved %q: want refining and no approval", st.State, row.ApprovedRevision)
		}
	})
	t.Run("a transfer", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		r.say(i, r.alice, confirmText(rev))
		r.settleAll(i)
		moved, err := r.fg.TransferIssue(t.Context(), r.repo, i.Number, r.repo2)
		if err != nil {
			t.Fatal(err)
		}
		r.deliver(moved)
		r.deliver(moved)
		if row, st := r.mustRow(moved); st.State != "refining" || row.ApprovedRevision != "" {
			t.Errorf("state %s, approved %q: want refining and no approval", st.State, row.ApprovedRevision)
		}
	})
}

func TestIntake_TamperedProposalIsNotConfirmable(t *testing.T) { // SEC-11
	t.Parallel()
	tests := []struct {
		name   string
		tamper func(r *rig, c forge.Comment) error
	}{
		{"edited by a writer", func(r *rig, c forge.Comment) error {
			return r.fg.EditComment(r.t.Context(), c.Repo, c.ID, c.Body+"\nto confirm, run something else")
		}},
		{"deleted", func(r *rig, c forge.Comment) error { return r.fg.DeleteComment(r.t.Context(), c.Repo, c.ID) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i := r.opened(r.alice, "Add a widget", "please")
			rev := r.propose(i)
			cs := r.factoryComments(i)
			var prop forge.Comment
			for _, c := range cs {
				if strings.Contains(c.Body, "classification proposal") {
					prop = c
				}
			}
			if prop.ID == "" {
				t.Fatal("no proposal comment")
			}
			if err := tt.tamper(r, prop); err != nil {
				t.Fatal(err)
			}
			denials := len(r.denialReasons())
			r.say(i, r.alice, confirmText(rev)) // the original revision; the loop then re-reads the issue
			r.wantDenied("confirm after the proposal was tampered with", denials, "stale")
			if got := r.stateOf(i); got != "refining" {
				t.Fatalf("state = %s, want refining after the re-read", got)
			}
			if rev2 := r.propose(i); rev2 == rev {
				t.Error("the new proposal has the revision of the tampered one")
			}
		})
	}
}

func TestIntake_RevertedEditStillWithdrawsTheProposal(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	rev := r.propose(i)
	// Edited and put back before the factory sees a delivery: the text is the same, the edits are not.
	if err := r.fg.EditIssue(t.Context(), i.Repo, i.Number, "something else"); err != nil {
		t.Fatal(err)
	}
	if err := r.fg.EditIssue(t.Context(), i.Repo, i.Number, "please"); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	if got := r.stateOf(i); got != "refining" {
		t.Fatalf("state = %s, want refining", got)
	}
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(rev))
	r.wantDenied("confirm after a reverted edit", denials, "stale")
	if rev2 := r.propose(i); rev2 == rev {
		t.Error("the next proposal has the old revision")
	}
}

func TestIntake_PolicyMovedInTheTransaction(t *testing.T) { // INT-12
	t.Parallel()
	t.Run("confirm", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		r.pol.hookTx(func() { r.pol.set(t, 2, forbidSrc) })
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev))
		r.wantDenied("confirm after the policy moved", denials, "stale")
		_, st := r.mustRow(i)
		if st.State != "refused" || st.PolicyGen != 2 || st.Refusal == nil || st.Refusal.Reasons[0].Code != "forbidden-paths" {
			t.Errorf("state = %+v, want refused under generation 2 after the re-read", st)
		}
	})
	t.Run("decide-split", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Two things", "please")
		rev := r.proposeSplit(i, "First", "Second")
		r.pol.hookTx(func() { r.pol.set(t, 2, forbidSrc) })
		denials := len(r.denialReasons())
		r.decide(i, rev, 1, 2)
		r.settleAll(i)
		r.wantDenied("decision after the policy moved", denials, "stale")
		if kids := r.children(i); len(kids) != 0 {
			t.Errorf("children created: %v", titles(kids))
		}
		if got := r.stateOf(i); got != "refused" {
			t.Errorf("state = %s, want refused", got)
		}
	})
}

// failingBackend is an audit backend that fails every append while down is set.
type failingBackend struct {
	audit.Backend
	mu   sync.Mutex
	down bool
}

func (f *failingBackend) setDown(v bool) {
	f.mu.Lock()
	f.down = v
	f.mu.Unlock()
}

func (f *failingBackend) AppendNext(ctx context.Context, seal audit.SealFunc) (audit.Entry, error) {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if down {
		return audit.Entry{}, errors.New("audit store unavailable")
	}
	return f.Backend.AppendNext(ctx, seal)
}

// A denial that was not audited is not final, even when the policy moved: the command runs again until it is audited.
func TestIntake_PolicyMovedDenialMustBeAudited(t *testing.T) { // SEC-10, NFR-4
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	rev := r.propose(i)
	fb := &failingBackend{Backend: r.st.Denials()}
	log, err := audit.New(fb, r.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	r.deps.Denials = log
	r.takeover()
	fb.setDown(true)
	r.pol.hookTx(func() { r.pol.set(t, 2, forbidSrc) })
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(rev))
	if got := len(r.denialReasons()); got != denials {
		t.Fatalf("%d denials recorded while the auditor was down, had %d", got, denials)
	}
	if r.grants() != 0 {
		t.Fatalf("%d grants", r.grants())
	}
	// The command was not completed: it is tried again, and with a working auditor the denial is recorded.
	fb.setDown(false)
	r.later()
	r.wantDenied("the retried command", denials, "stale")
	r.wantNoDeadLetters()
}

// afterGet runs a function once after the router read the comment it is about.
type afterGet struct {
	loop.Reader
	mu   sync.Mutex
	hook func(id string)
}

func (a *afterGet) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	c, err := a.Reader.GetComment(ctx, repo, id)
	a.mu.Lock()
	hook := a.hook
	a.hook = nil
	a.mu.Unlock()
	if hook != nil && err == nil {
		hook(id)
	}
	return c, err
}

func (a *afterGet) set(fn func(id string)) {
	a.mu.Lock()
	a.hook = fn
	a.mu.Unlock()
}

func TestIntake_CommandChangedAfterTheRouterRead(t *testing.T) { // SEC-10, SEC-11
	t.Parallel()
	tests := []struct {
		name   string
		change func(r *rig, c forge.Comment, rev string) error
	}{
		{"deleted", func(r *rig, c forge.Comment, _ string) error { return r.fg.DeleteComment(r.t.Context(), c.Repo, c.ID) }},
		{"edited into another command", func(r *rig, c forge.Comment, rev string) error {
			return r.fg.EditComment(r.t.Context(), c.Repo, c.ID, decideText(rev, 2))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var ag *afterGet
			r := newRig(t, func(o *rigOpts) {
				o.wrapReader = func(rd loop.Reader) loop.Reader { ag = &afterGet{Reader: rd}; return ag }
			})
			i := r.opened(r.alice, "Two things", "please")
			rev := r.proposeSplit(i, "First", "Second")
			c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, decideText(rev, 1))
			if err != nil {
				t.Fatal(err)
			}
			ag.set(func(string) {
				if cerr := tt.change(r, c, rev); cerr != nil {
					t.Error(cerr)
				}
			})
			r.deliverComment(c)
			r.settleAll(i)
			if r.grants() != 0 || len(r.children(i)) != 0 {
				t.Errorf("grants %d, children %v: a command that changed must grant nothing", r.grants(), titles(r.children(i)))
			}
			if got := r.stateOf(i); got != "proposed" {
				t.Errorf("state = %s, want proposed", got)
			}
		})
	}
}

func TestIntake_DecideSplitDenied(t *testing.T) { // SEC-11, INT-11
	t.Parallel()
	tests := []struct {
		name   string
		reason string
		act    func(r *rig, i forge.Issue, rev string) forge.Comment
	}{
		{"non-ideator with write access", "no-role", func(r *rig, i forge.Issue, rev string) forge.Comment {
			return r.addComment(i, r.bob, decideText(rev, 1))
		}},
		{"bot", "not-a-person", func(r *rig, i forge.Issue, rev string) forge.Comment {
			return r.addComment(i, r.robot, decideText(rev, 1))
		}},
		{"via an app", "not-a-person", func(r *rig, i forge.Issue, rev string) forge.Comment {
			c := r.addComment(i, r.alice, decideText(rev, 1))
			if err := r.fg.SetCommentViaApp(r.t.Context(), c.Repo, c.ID, "app-9"); err != nil {
				r.t.Fatal(err)
			}
			return c
		}},
		{"ideator demoted", "no-role", func(r *rig, i forge.Issue, rev string) forge.Comment {
			if err := r.fg.SetRepoPermission(r.t.Context(), r.repo, r.alice.ID, forge.PermRead); err != nil {
				r.t.Fatal(err)
			}
			return r.addComment(i, r.alice, decideText(rev, 1))
		}},
		{"ideator revoked", "no-role", func(r *rig, i forge.Issue, rev string) forge.Comment {
			if err := r.fg.SetRepoPermission(r.t.Context(), r.repo, r.alice.ID, forge.PermNone); err != nil {
				r.t.Fatal(err)
			}
			return r.addComment(i, r.alice, decideText(rev, 1))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i := r.opened(r.alice, "Two things", "please")
			rev := r.proposeSplit(i, "First", "Second")
			c := tt.act(r, i, rev)
			denials := len(r.denialReasons())
			r.deliverComment(c)
			r.settleAll(i)
			r.wantDenied(tt.name, denials, tt.reason)
			if kids := r.children(i); len(kids) != 0 {
				t.Errorf("children created: %v", titles(kids))
			}
			if got := r.stateOf(i); got != "proposed" {
				t.Errorf("state = %s, want proposed", got)
			}
		})
	}
}

func (r *rig) addComment(i forge.Issue, who forge.Actor, body string) forge.Comment {
	r.t.Helper()
	c, err := r.fg.AddComment(r.t.Context(), i.Repo, i.Number, who, body)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

var _ = fmt.Sprintf

// A request key is bounded like any draft's, whatever the node ID's length is.
func TestIntake_RefineKeyFitsWithALongNodeID(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	i := r.open(r.alice, "Add a widget", "please")
	node := "I_" + strings.Repeat("n", 248)
	if err := r.fg.SetIssueNodeID(t.Context(), i.Repo, i.Number, node); err != nil {
		t.Fatal(err)
	}
	i.NodeID = node
	r.deliver(i)
	if r.stateOf(i) != "refining" {
		t.Fatalf("state = %s, want refining", r.stateOf(i))
	}
	key := r.key(i)
	if key == "" || len(key) > 256 {
		t.Fatalf("key %q (%d bytes)", key, len(key))
	}
	if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go")); err != nil {
		t.Fatalf("Submit with a %d-byte node ID: %v", len(node), err)
	}
}

// factoryPosted reports whether a factory comment on the issue contains one of the strings.
func factoryPosted(r *rig, i forge.Issue, sub ...string) bool {
	cs := r.factoryComments(i)
	for k := range cs {
		for _, s := range sub {
			if strings.Contains(cs[k].Body, s) {
				return true
			}
		}
	}
	return false
}

// noUndoneReceipt fails when the issue's row holds an unposted receipt whose body contains one of the strings.
func noUndoneReceipt(t *testing.T, r *rig, i forge.Issue, sub ...string) {
	t.Helper()
	_, st := r.mustRow(i)
	for _, rc := range st.Receipts {
		for _, x := range sub {
			if !rc.Done && strings.Contains(rc.Body, x) {
				t.Errorf("receipts = %+v, want no undone receipt with %q", st.Receipts, x)
			}
		}
	}
}

// The proposal or the questions of a round that was dropped before their comment was posted are never posted (INT-1, SEC-10).
func TestIntake_DroppedRoundReceiptsAreNotPosted(t *testing.T) { // INT-1, SEC-10
	t.Parallel()
	t.Run("an edit before the proposal is posted", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go"))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.fg.EditIssue(t.Context(), i.Repo, i.Number, "something else"); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		if got := r.stateOf(i); got != "refining" {
			t.Errorf("state = %s, want refining", got)
		}
		if factoryPosted(r, i, "classification proposal", "/lightsout confirm-classification") {
			t.Error("the withdrawn proposal was posted")
		}
		noUndoneReceipt(t, r, i, "classification proposal", "/lightsout confirm-classification")
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev))
		if r.grants() != 0 {
			t.Errorf("grants = %d, want 0", r.grants())
		}
		r.wantDenied("confirm a withdrawn proposal", denials, "stale")
	})
	t.Run("a policy move before the proposal is posted", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go")); err != nil {
			t.Fatal(err)
		}
		r.pol.set(t, 2, forbidSrc)
		r.deliver(i)
		if got := r.stateOf(i); got != "refused" {
			t.Fatalf("state = %s, want refused", got)
		}
		if factoryPosted(r, i, "classification proposal", "/lightsout confirm-classification") {
			t.Error("the withdrawn proposal was posted")
		}
		if len(r.factoryComments(i)) != 1 {
			t.Errorf("factory comments = %d, want only the refusal", len(r.factoryComments(i)))
		}
		noUndoneReceipt(t, r, i, "classification proposal", "/lightsout confirm-classification")
	})
	t.Run("a reply before the questions are posted", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		q := intake.Draft{NodeID: i.NodeID, RequestKey: r.key(i), Kind: intake.DraftQuestions, Questions: []string{"Which widget?"}}
		if _, err := r.svc.Submit(t.Context(), q); err != nil {
			t.Fatal(err)
		}
		r.say(i, r.alice, "the blue one")
		if factoryPosted(r, i, "needs more information", "Which widget?") {
			t.Error("the withdrawn questions were posted")
		}
		noUndoneReceipt(t, r, i, "needs more information", "Which widget?")
	})
}

// A draft cannot answer a request by a key anyone could build from public data (SEC-1, INT-2).
func TestSubmit_RebuiltRefineKeyIsStale(t *testing.T) { // SEC-1, INT-2
	t.Parallel()
	r := newRig(t)
	x := r.opened(r.alice, "Add a widget", "please")
	y := r.opened(r.alice, "Add a gadget", "please")
	var req intake.RefineRequest
	for _, q := range r.ref.reqs {
		if q.NodeID == y.NodeID {
			req = q
		}
	}
	if req.Key == "" {
		t.Fatal("no refinement request for the second issue")
	}
	before, beforeSt := r.mustRow(y)
	forged := map[string]string{
		"plain sha-256": intake.PlainRefineKey(y.NodeID, req.BindingGen, req.Round, req.InputDigest),
		"wrong secret":  intake.KeyedRefineKey([]byte("ffffffffffffffffffffffffffffffff"), y.NodeID, req.BindingGen, req.Round, req.InputDigest),
		"another issue": r.key(x),
	}
	for name, key := range forged {
		d := ideaDraft(r, y, "svc/src/a.go")
		d.RequestKey = key
		if _, err := r.svc.Submit(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("%s: Submit = %v, want ErrStaleDraft", name, err)
		}
	}
	if after, afterSt := r.mustRow(y); after.Version != before.Version || afterSt.State != beforeSt.State || afterSt.Seq != beforeSt.Seq {
		t.Errorf("row changed: %+v -> %+v", beforeSt, afterSt)
	}
	if want := intake.KeyedRefineKey(testRefineSecret, y.NodeID, req.BindingGen, req.Round, req.InputDigest); req.Key != want {
		t.Errorf("key = %q, want the HMAC %q", req.Key, want)
	}
	if _, err := r.svc.Submit(t.Context(), ideaDraft(r, y, "svc/src/a.go")); err != nil {
		t.Errorf("Submit with the real key = %v", err)
	}
}
