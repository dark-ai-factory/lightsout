// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// countingForge counts the writes the service makes and can lose or half-lose comment posts.
type countingForge struct {
	intake.Forge
	mu     sync.Mutex
	writes map[string]int
	// ambiguous is how many comment posts are accepted by the forge and then reported as errors; failing is how many
	// are not accepted at all.
	ambiguous, failing int
	// afterAmbiguous runs after an accepted post that is reported lost, as someone else's edit of it would.
	afterAmbiguous func(forge.Comment)
}

func (c *countingForge) count(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writes == nil {
		c.writes = map[string]int{}
	}
	c.writes[name]++
}

func (c *countingForge) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.writes {
		n += v
	}
	return n
}

func (c *countingForge) get(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes[name]
}

func (c *countingForge) AddLabels(ctx context.Context, repo forge.RepoID, n int, labels ...string) error {
	c.count("AddLabels")
	return c.Forge.AddLabels(ctx, repo, n, labels...)
}

func (c *countingForge) RemoveLabel(ctx context.Context, repo forge.RepoID, n int, label string) error {
	c.count("RemoveLabel")
	return c.Forge.RemoveLabel(ctx, repo, n, label)
}

func (c *countingForge) SetIssueType(ctx context.Context, repo forge.RepoID, n int, t forge.IssueType) (forge.TypeMechanism, error) {
	c.count("SetIssueType")
	return c.Forge.SetIssueType(ctx, repo, n, t)
}

func (c *countingForge) CreateIssue(ctx context.Context, in forge.NewIssue, key string) (forge.Issue, error) {
	c.count("CreateIssue")
	return c.Forge.CreateIssue(ctx, in, key)
}

func (c *countingForge) AddSubIssue(ctx context.Context, repo forge.RepoID, parent, child int) error {
	c.count("AddSubIssue")
	return c.Forge.AddSubIssue(ctx, repo, parent, child)
}

func (c *countingForge) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	c.count("CreateComment")
	c.mu.Lock()
	failing, ambiguous := c.failing > 0, c.ambiguous > 0
	switch {
	case failing:
		c.failing--
	case ambiguous:
		c.ambiguous--
	}
	c.mu.Unlock()
	if failing {
		return forge.Comment{}, errors.New("forge unavailable")
	}
	cm, err := c.Forge.CreateComment(ctx, repo, issue, body)
	if err == nil && ambiguous {
		if c.afterAmbiguous != nil {
			c.afterAmbiguous(cm)
		}
		return forge.Comment{}, errors.New("timeout after the forge accepted the comment")
	}
	return cm, err
}

func withCounting(cf *countingForge) func(*rigOpts) {
	return func(o *rigOpts) { o.wrapForge = func(f *fake.Forge) intake.Forge { cf.Forge = f; return cf } }
}

// webhooks feeds back every event the forge would have sent for the issue as it stands: one for the issue and one
// for each of its comments, the factory's own included.
func (r *rig) webhooks(i forge.Issue) {
	r.t.Helper()
	cs, err := r.fg.ListComments(r.t.Context(), i.Repo, i.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	for k := range cs {
		c := &cs[k]
		r.enqueue(r.name(), forge.EventHint{
			Event: "issue_comment", Action: "created", InstallationID: installation, RepositoryID: string(c.Repo),
			Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(c.Issue)},
		})
	}
	r.enqueue(r.name(), r.hintFor(i, "labeled"))
	r.drain()
}

func TestOutbox_ConvergesAfterEditAndOwnWebhooks(t *testing.T) { // INT-3, NFR-5
	t.Parallel()
	cf := &countingForge{}
	r := newRig(t, withCounting(cf), func(o *rigOpts) { o.issueTypes = true })
	cf.afterAmbiguous = func(c forge.Comment) {
		if err := r.fg.EditComment(t.Context(), c.Repo, c.ID, c.Body+"\nedited by a stranger"); err != nil {
			t.Error(err)
		}
	}
	i := r.opened(r.alice, "Add a widget", "please")
	rev := r.propose(i)
	// The next comment post is accepted by the forge and reported as lost.
	cf.mu.Lock()
	cf.ambiguous = 1
	cf.mu.Unlock()
	r.say(i, r.alice, confirmText(rev))
	// A person drifts the labels, and every webhook the factory's own writes caused is fed back.
	if err := r.fg.AddLabels(t.Context(), i.Repo, i.Number, "TYPE:Bug", "type:security", "lightsout:intake-proposed", "Lightsout:Intake-Refining"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r.webhooks(i)
		r.later() // a comment post the forge failed is tried again after the loop's backoff
	}
	got := r.labels(i)
	if want := []string{"lightsout:intake-scenarios", "type:security"}; !slices.Equal(got, want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	if is := r.issue(i); is.Type != "feature" {
		t.Errorf("type = %q", is.Type)
	}
	// Exactly one unedited copy of each receipt stands.
	_, st := r.mustRow(i)
	for _, rc := range st.Receipts {
		exact := 0
		for _, c := range r.factoryComments(i) {
			if c.Body == rc.Body && c.Edit == forge.EditOriginal {
				exact++
			}
		}
		if exact != 1 || !rc.Done {
			t.Errorf("receipt %s: %d exact copies, done %v", rc.Marker, exact, rc.Done)
		}
	}
	if !strings.Contains(r.logs.String(), "intake_receipt_mismatch") {
		t.Error("the edited receipt was not reported")
	}
	// Converged: another round of webhooks writes nothing at all.
	writes, refinements, decisions := cf.total(), r.ref.calls(), r.head(store.ChainDecision).Seq
	for range 2 {
		r.webhooks(i)
	}
	if cf.total() != writes || r.ref.calls() != refinements || r.head(store.ChainDecision).Seq != decisions {
		t.Errorf("a settled issue was written to: forge writes %d -> %d, refinements %d -> %d, audit %d -> %d",
			writes, cf.total(), refinements, r.ref.calls(), decisions, r.head(store.ChainDecision).Seq)
	}
	r.wantNoDeadLetters()
}

func TestOutbox_LabelFallbackSettles(t *testing.T) { // INT-3, NFR-5
	t.Parallel()
	cf := &countingForge{}
	r := newRig(t, withCounting(cf), func(o *rigOpts) { o.issueTypes = false })
	i := r.opened(r.alice, "Add a widget", "please")
	if err := r.fg.AddLabels(t.Context(), i.Repo, i.Number, "type:security"); err != nil {
		t.Fatal(err)
	}
	rev := r.propose(i)
	r.say(i, r.alice, confirmText(rev))
	for range 3 {
		r.webhooks(i)
		r.later()
	}
	if got, want := r.labels(i), []string{"lightsout:intake-scenarios", "type:feature", "type:security"}; !slices.Equal(got, want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	writes, sets := cf.total(), cf.get("SetIssueType")
	if sets != 1 {
		t.Errorf("SetIssueType called %d times, want once", sets)
	}
	for range 3 {
		r.webhooks(i)
	}
	if cf.total() != writes || cf.get("SetIssueType") != sets {
		t.Errorf("a settled issue was written to: forge writes %d -> %d, SetIssueType %d -> %d", writes, cf.total(), sets, cf.get("SetIssueType"))
	}
	r.wantNoDeadLetters()
}

func TestSync_AmbiguousCommentReconciled(t *testing.T) { // NFR-5
	t.Parallel()
	t.Run("accepted then reported lost", func(t *testing.T) {
		t.Parallel()
		cf := &countingForge{ambiguous: 1}
		r := newRig(t, withCounting(cf))
		i := r.opened(r.alice, "Add a widget", "please")
		r.propose(i)
		r.later()
		if n := len(r.factoryComments(i)); n != 1 {
			t.Fatalf("%d factory comments, want exactly the one the forge accepted", n)
		}
		if got := cf.get("CreateComment"); got != 1 {
			t.Errorf("%d comment posts, want 1: the second pass found the first", got)
		}
		_, st := r.mustRow(i)
		if len(st.Receipts) != 1 || !st.Receipts[0].Done {
			t.Errorf("receipts = %+v", st.Receipts)
		}
	})
	t.Run("not accepted", func(t *testing.T) {
		t.Parallel()
		cf := &countingForge{failing: 1}
		r := newRig(t, withCounting(cf))
		i := r.opened(r.alice, "Add a widget", "please")
		r.propose(i)
		r.later()
		if n := len(r.factoryComments(i)); n != 1 {
			t.Fatalf("%d factory comments, want the receipt posted by the next pass", n)
		}
		if got := cf.get("CreateComment"); got != 2 {
			t.Errorf("%d comment posts, want 2", got)
		}
		r.wantNoDeadLetters()
	})
}

func TestIntake_ClosedWithdrawnReopenedRefines(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	rev := r.propose(i)
	if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	row, st := r.mustRow(i)
	if st.State != "withdrawn" || row.CurrentRevision != "" {
		t.Fatalf("state = %s, current revision %q", st.State, row.CurrentRevision)
	}
	if got := r.labels(i); !slices.Equal(got, []string{"lightsout:intake-withdrawn"}) {
		t.Errorf("labels = %v", got)
	}
	denials := len(r.denialReasons())
	r.say(i, r.alice, confirmText(rev))
	r.wantDenied("confirm on a closed issue", denials, "stale")
	calls := r.ref.calls()
	if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	_, st = r.mustRow(i)
	if st.State != "refining" || st.Proposal != nil || r.ref.calls() != calls+1 {
		t.Errorf("state = %+v, refinements %d -> %d: want refining and a new request", st, calls, r.ref.calls())
	}
	// A closed issue that never had a row is not started.
	c := r.open(r.alice, "closed on arrival", "x")
	if err := r.fg.SetIssueState(t.Context(), c.Repo, c.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.deliver(c)
	if _, _, ok := r.rowOf(c.NodeID); ok {
		t.Error("a closed issue got a row")
	}
}

func TestIntake_EveryTransitionAudited(t *testing.T) { // INT-1, NFR-4
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	r.propose(i)
	r.say(i, r.alice, "actually make it blue")
	rev := r.propose(i)
	r.say(i, r.alice, confirmText(rev))
	if err := r.fg.EditIssueTitle(t.Context(), i.Repo, i.Number, "A different title"); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueClosed); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	if err := r.fg.SetIssueState(t.Context(), i.Repo, i.Number, forge.IssueOpen); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	want := []struct{ from, to, basis string }{
		{"none", "refining", "arrival"},
		{"refining", "proposed", "proposal"},
		{"proposed", "refining", "input-changed"},
		{"refining", "proposed", "proposal"},
		{"proposed", "classified", "confirmed"},
		{"classified", "scenarios", "scenarios-requested"},
		{"scenarios", "refining", "input-changed"},
		{"refining", "withdrawn", "closed"},
		{"withdrawn", "refining", "reopened"},
	}
	ts := r.transitions(i.NodeID)
	if len(ts) != len(want) {
		for _, e := range ts {
			t.Logf("%s -> %s (%s)", e.Attrs["from"], e.Target, e.Attrs["basis"])
		}
		t.Fatalf("%d transitions, want %d", len(ts), len(want))
	}
	for k, e := range ts {
		if e.Attrs["from"] != want[k].from || e.Target != want[k].to || e.Attrs["basis"] != want[k].basis {
			t.Errorf("transition %d = %s -> %s (%s), want %+v", k, e.Attrs["from"], e.Target, e.Attrs["basis"], want[k])
		}
		if e.Actor.Kind != audit.ActorFactory || e.Actor.ID != "lightsout-intake" || e.TemplateVersion != buildVer ||
			e.Subject.Kind != audit.SubjectIssue || e.Subject.Repo != string(r.repo) || e.Outcome != "ok" ||
			e.Attrs["ideator"] != forgeName+":"+r.alice.ID || e.Attrs["binding_gen"] != "1" {
			t.Errorf("transition %d = %+v", k, e)
		}
		if _, ok := e.Attrs["revision"]; !ok {
			t.Errorf("transition %d has no revision attribute", k)
		}
	}
	if got := r.stateOf(i); got != "refining" {
		t.Errorf("state = %s", got)
	}
}

// commandFor builds the router's issue command for a comment, the way the router does.
func (r *rig) commandFor(c forge.Comment, verb string, op authz.Operation, rev, choice string) loop.IssueCommand {
	r.t.Helper()
	is, err := r.fg.GetIssue(r.t.Context(), c.Repo, c.Issue)
	if err != nil {
		r.t.Fatal(err)
	}
	cm, err := r.fg.GetComment(r.t.Context(), c.Repo, c.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.Repo)},
		Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: string(is.Repo), ID: is.NodeID},
	}
	cmd := loop.Command{Verb: verb, Revision: rev, Choice: choice}
	return loop.IssueCommand{Comment: cm, Issue: is, Command: cmd, Decision: loop.CommentDecision(forgeName, cm, loc, op, cmd)}
}

// retryTx runs one operation as the loop would: the whole of it again when the store says it lost a race.
func retryTx(t *testing.T, r *rig, attempts *int, op func() (func(context.Context, store.Txn) error, error)) error {
	t.Helper()
	for range 50 {
		*attempts++
		fn, err := op()
		if err != nil {
			return err
		}
		if fn == nil {
			return nil
		}
		err = r.st.Tx(t.Context(), fn)
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrRetry) {
			continue
		}
		return err
	}
	return errors.New("no progress in 50 attempts")
}

// Commands and re-reads of one issue run at once and make bounded progress: every one finishes, the ones that lose
// a race run again, and exactly one confirmation is granted.
func TestIntake_ContentionMakesProgress(t *testing.T) { //nolint:gocognit // one scenario run on each store // NFR-5
	t.Parallel()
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
			r := newRig(t, func(o *rigOpts) { o.mk = mk })
			i := r.opened(r.alice, "Add a widget", "please")
			rev := r.propose(i)
			var comments []forge.Comment
			for range 4 {
				c, err := r.fg.AddComment(t.Context(), i.Repo, i.Number, r.alice, confirmText(rev))
				if err != nil {
					t.Fatal(err)
				}
				comments = append(comments, c)
			}
			var wg sync.WaitGroup
			var mu sync.Mutex
			attempts, denied, failed := 0, 0, 0
			run := func(op func(n *int) error) {
				wg.Go(func() {
					n := 0
					err := op(&n)
					mu.Lock()
					defer mu.Unlock()
					attempts += n
					switch {
					case err == nil:
					case errors.Is(err, authz.ErrDenied):
						denied++
					default:
						failed++
						t.Errorf("an operation failed: %v", err)
					}
				})
			}
			for _, c := range comments {
				run(func(n *int) error {
					return retryTx(t, r, n, func() (func(context.Context, store.Txn) error, error) {
						return r.svc.HandleIssueCommand(t.Context(), r.commandFor(c, intake.VerbConfirm, authz.OpConfirmClassification, rev, ""))
					})
				})
			}
			for range 6 {
				run(func(n *int) error {
					return retryTx(t, r, n, func() (func(context.Context, store.Txn) error, error) {
						return r.svc.RereadIssue(t.Context(), i.Repo, i.Number)
					})
				})
			}
			wg.Wait()
			if failed != 0 {
				t.FailNow()
			}
			if r.grants() != 1 || !confirmedState(r.stateOf(i)) {
				t.Fatalf("grants %d, state %s: want exactly one grant", r.grants(), r.stateOf(i))
			}
			if denied != len(comments)-1 {
				t.Errorf("%d denials, want %d", denied, len(comments)-1)
			}
			if limit := 10 * (len(comments) + 6); attempts > limit {
				t.Errorf("%d attempts for %d operations: not bounded progress", attempts, len(comments)+6)
			}
			// The state stays consistent and converges within a few passes. On PostgreSQL an item that loses a
			// compare-and-swap to another item of the same issue is rescheduled after the loop's backoff, and the rig's
			// clock is frozen, so each pass first lets the backoff elapse.
			row, st := r.mustRow(i)
			for range 5 {
				if st.State == "scenarios" {
					break
				}
				r.later()
				r.settleAll(i)
				row, st = r.mustRow(i)
			}
			if st.State != "scenarios" || row.ApprovedRevision != rev {
				t.Errorf("row = %+v, state %+v", row, st)
			}
		})
	}
}
