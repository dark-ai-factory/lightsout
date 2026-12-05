// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// gatedReader blocks GetComment while armed, and can fail it, so a test controls what a re-read sees and when.
type gatedReader struct {
	loop.Reader
	mu      sync.Mutex
	gate    chan struct{} // if non-nil, GetComment waits for it to close
	entered chan struct{}
	err     error
	calls   int
	rewrite func(forge.Comment) forge.Comment
}

func (g *gatedReader) GetComment(ctx context.Context, repo forge.RepoID, id string) (forge.Comment, error) {
	g.mu.Lock()
	g.calls++
	gate, entered, err, rewrite := g.gate, g.entered, g.err, g.rewrite
	g.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		<-gate
	}
	if err != nil {
		return forge.Comment{}, err
	}
	c, cerr := g.Reader.GetComment(ctx, repo, id)
	if cerr == nil && rewrite != nil {
		c = rewrite(c)
	}
	return c, cerr
}

func (g *gatedReader) set(fn func(*gatedReader)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(g)
}

func gated(g **gatedReader) func(*rigOpts) {
	return func(o *rigOpts) {
		o.reader = func(r loop.Reader) loop.Reader { *g = &gatedReader{Reader: r}; return *g }
	}
}

func TestScope_EmptyRepositoryNeverMatchesARepositoryEntry_SEC10(t *testing.T) {
	t.Parallel()
	s, err := loop.NewStaticScope("github", []string{"42"}, []string{"7"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		forge, inst, repo string
		want              bool
	}{
		{"repository entry", "github", "42", "7", true},
		{"installation only", "github", "42", "", true},
		{"unknown repository", "github", "42", "8", false},
		{"repository under another installation", "github", "43", "7", false},
		{"installation-only, unknown installation", "github", "43", "", false},
		{"other forge", "gitlab", "42", "7", false},
	} {
		got, aerr := s.Allowed(t.Context(), tc.forge, tc.inst, tc.repo)
		if aerr != nil || got != tc.want {
			t.Errorf("%s: Allowed = %v, %v, want %v", tc.name, got, aerr, tc.want)
		}
	}
	// An empty ID can never become an entry, so "" cannot match a repository-level one.
	if _, err = loop.NewStaticScope("github", []string{"42"}, []string{""}); err == nil {
		t.Error("a scope with an empty repository entry was accepted")
	}
	if _, err = loop.NewStaticScope("github", []string{""}, nil); err == nil {
		t.Error("a scope with an empty installation entry was accepted")
	}
	// A scope that lists only repositories (no matching installation) answers installation-only false.
	only, _ := loop.NewStaticScope("github", []string{"1"}, []string{"7"})
	if ok, _ := only.Allowed(t.Context(), "github", "42", ""); ok {
		t.Error("installation-only query matched through a repository entry")
	}
}

func TestEvents_HintNamingOutOfScopeRepoIsDeadLettered_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, nil)
		c := r.comment(r.alice, "hello")
		r.deliverHint("d1", forge.EventHint{
			Event: "issue_comment", InstallationID: installation, RepositoryID: string(r.repo),
			RelatedRepositoryIDs: []string{"r-elsewhere"}, // a related repository outside the install
			Subject:              forge.EventSubject{ID: c.ID, Number: "1"},
		})
		r.drain()
		var gerr error
		_ = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, gerr = tx.GetSubject(ctx, r.key(c.ID))
			return nil
		})
		if !errors.Is(gerr, store.ErrNotFound) {
			t.Fatalf("an out-of-scope hint created scheduling state: %v", gerr)
		}
		// Nothing was enqueued for it either: only the dead delivery existed.
		r.clock.Advance(time.Hour)
		if n := r.drain(); n != 0 {
			t.Fatalf("%d items ran after the dead letter", n)
		}
	})
}

func TestEvents_InstallationOnlyEventUsesInstallationScope_SEC10(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	// An installation-level hint has no repository: it is allowed by installation alone and becomes an "install"
	// subject, not a repository one.
	r.deliverHint("d1", forge.EventHint{Event: "installation", Action: "suspend", InstallationID: installation, Subject: forge.EventSubject{ID: "inst-1"}})
	r.drain()
	var s store.Subject
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		s, gerr = tx.GetSubject(ctx, store.SubjectKey{Forge: forgeName, Type: "install", ID: "inst-1"})
		return gerr
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Done != 1 || s.Wanted != 1 || s.Outstanding != "" {
		t.Fatalf("install subject = %+v, want settled by the placeholder re-read", s)
	}
	// Another installation's installation-level hint is refused.
	r.deliverHint("d2", forge.EventHint{Event: "installation", InstallationID: "someone-else", Subject: forge.EventSubject{ID: "x"}})
	r.drain()
	err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, gerr := tx.GetSubject(ctx, store.SubjectKey{Forge: forgeName, Type: "install", ID: "x"})
		return gerr
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a foreign installation's hint created state: %v", err)
	}
}

func TestEvents_TwoDeliveriesOneSubjectOneOutstandingReread_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, func(o *rigOpts) { gated(&rd)(o); o.cfg = loop.Config{Workers: 1} })
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		r.deliver("d2", c)
		// Run only the two forge-event items (one worker, one at a time): the re-read they queue does not run.
		for range 2 {
			if n, err := r.lp.Step(t.Context()); err != nil || n != 1 {
				t.Fatalf("step ran %d (%v), want one delivery", n, err)
			}
		}
		s := r.subject(c.ID)
		want := store.Subject{Key: r.key(c.ID), Version: 2, Wanted: 2, Done: 0, Allocated: 1, Outstanding: "reread/fake/" + string(r.repo) + "/comment/" + c.ID + "/1"}
		if diff := cmp.Diff(want, s); diff != "" {
			t.Fatalf("subject (-want +got):\n%s", diff)
		}
		// Exactly one re-read item exists.
		ls, err := r.st.Lease(t.Context(), "probe", 10, time.Minute)
		if err != nil || len(ls) != 1 || ls[0].Key != s.Outstanding {
			t.Fatalf("queued after two deliveries: %v %v, want exactly %q", ls, err, s.Outstanding)
		}
	})
}

func TestEvents_DeliveryDuringReread_LeadsToSuccessor_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, gated(&rd))
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		if n := r.drainOne(); n != 1 { // the delivery: wanted 1, reread /1 outstanding
			t.Fatalf("ran %d", n)
		}
		gate, entered := make(chan struct{}), make(chan struct{}, 1)
		rd.set(func(g *gatedReader) { g.gate, g.entered = gate, entered })
		done := make(chan int, 1)
		go func() { done <- r.drainOne() }() // the re-read: snapshot wanted=1, then blocks reading the comment
		<-entered
		r.deliver("d2", c) // arrives while the re-read is leased
		rd.set(func(g *gatedReader) { g.gate = nil })
		if n, err := r.lp.Step(t.Context()); err != nil || n != 1 {
			t.Fatalf("second delivery: ran %d (%v)", n, err)
		}
		mid := r.subject(c.ID)
		if mid.Wanted != 2 || mid.Allocated != 1 || mid.Outstanding == "" {
			t.Fatalf("the second delivery was not coalesced into the outstanding re-read: %+v", mid)
		}
		close(gate)
		<-done
		s := r.subject(c.ID)
		key2 := "reread/fake/" + string(r.repo) + "/comment/" + c.ID + "/2"
		if s.Done != 1 || s.Wanted != 2 || s.Allocated != 2 || s.Outstanding != key2 {
			t.Fatalf("after the first re-read: %+v, want done 1, wanted 2 and successor %q outstanding", s, key2)
		}
		r.drain() // the successor
		s = r.subject(c.ID)
		if s.Done != 2 || s.Outstanding != "" || s.Allocated != 2 {
			t.Fatalf("after the successor: %+v, want settled with no key reused", s)
		}
	})
}

func TestEvents_DeadLetteredRereadIsRepairedWithoutAWebhook_NFR5(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, func(o *rigOpts) {
			gated(&rd)(o)
			o.cfg = loop.Config{MaxAttempts: 2, BackoffBase: time.Second, BackoffMax: time.Second}
		})
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		rd.set(func(g *gatedReader) { g.err = fmt.Errorf("list: %w", forge.ErrIncomplete) })
		for range 6 {
			r.drain()
			r.clock.Advance(time.Hour)
		}
		s := r.subject(c.ID)
		if s.Outstanding != "" || !s.Dirty() {
			t.Fatalf("after the dead letter: %+v, want nothing outstanding but still dirty", s)
		}
		if n, err := r.events.Repair(t.Context()); err != nil || n != 1 {
			t.Fatalf("Repair = %d, %v, want 1", n, err)
		}
		s = r.subject(c.ID)
		if s.Outstanding != "reread/fake/"+string(r.repo)+"/comment/"+c.ID+"/2" || s.Allocated != 2 {
			t.Fatalf("repaired subject: %+v, want a fresh key /2", s)
		}
		if n, _ := r.events.Repair(t.Context()); n != 0 {
			t.Fatalf("a second repair rescheduled %d, want 0 (a re-read is outstanding)", n)
		}
		rd.set(func(g *gatedReader) { g.err = nil }) // the forge recovered
		r.drain()
		if s = r.subject(c.ID); s.Dirty() || s.Outstanding != "" || s.Done != 1 {
			t.Fatalf("after recovery: %+v, want settled", s)
		}
		if n, _ := r.events.Repair(t.Context()); n != 0 {
			t.Fatalf("repair found %d dirty subjects after recovery", n)
		}
	})
}

func TestEvents_RepairTaskRunsOnTheLoop_NFR5(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	task := r.events.Task()
	if task.Name == "" || task.Every <= 0 || task.Run == nil {
		t.Fatalf("task = %+v", task)
	}
	if err := task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestEvents_PermanentFailureSettlesTheSubject_NFR5(t *testing.T) {
	t.Parallel()
	var rd *gatedReader
	r := newRig(t, memOnly, gated(&rd))
	c := r.comment(r.alice, "hello")
	r.deliver("d1", c)
	// At execution the comment turns out to live in a repository outside the install (a transfer).
	rd.set(func(g *gatedReader) {
		g.rewrite = func(c forge.Comment) forge.Comment { c.Repo = "r-out"; return c }
	})
	r.drain()
	s := r.subject(c.ID)
	if s.Outstanding != "" || s.Dirty() {
		t.Fatalf("subject = %+v, want a permanent dead letter to settle it", s)
	}
	if n, _ := r.events.Repair(t.Context()); n != 0 {
		t.Fatalf("repair re-queued an out-of-scope subject (%d)", n)
	}
	// A later delivery counts again.
	r.deliver("d2", c)
	r.drain()
	if s = r.subject(c.ID); s.Wanted != 2 {
		t.Fatalf("later delivery: %+v", s)
	}
}

func TestEvents_ObjectTransferredOutOfScopeAtExecution_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk, nil)
		r.seedRow()
		c := r.comment(r.alice, r.approve())
		out, err := r.fg.AddRepo(t.Context(), "elsewhere", false) // exists on the forge, not in the install
		if err != nil {
			t.Fatal(err)
		}
		r.deliver("d1", c)
		// The issue is transferred after the delivery, before the loop re-reads: the comment moves with it.
		if _, err = r.fg.TransferIssue(t.Context(), r.repo, r.issue.Number, out); err != nil {
			t.Fatal(err)
		}
		r.drain()
		if got := r.state(); got != "new" {
			t.Fatalf("state = %q: a command was executed for an object that left the install", got)
		}
		if h := r.decisionHead(); h.Seq != 0 {
			t.Fatalf("a grant was recorded for a transferred object: %+v", h)
		}
		if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
			t.Fatalf("subject = %+v, want settled", s)
		}
	})
}

func TestEvents_ReaderReportingAnOutOfScopeRepoIsRefused_SEC10(t *testing.T) {
	t.Parallel()
	var rd *gatedReader
	r := newRig(t, memOnly, gated(&rd))
	r.seedRow()
	c := r.comment(r.alice, r.approve())
	rd.set(func(g *gatedReader) {
		g.rewrite = func(c forge.Comment) forge.Comment { c.Repo = "r-out"; return c }
	})
	r.deliver("d1", c)
	r.drain()
	if r.state() != "new" || r.decisionHead().Seq != 0 {
		t.Fatalf("a comment the forge places out of scope acted: state %q", r.state())
	}
	// Pinned: the actual-repository recheck dead-letters the re-read as out-of-scope.
	key := "reread/fake/" + string(r.repo) + "/comment/" + c.ID + "/1"
	if got := r.deadLetters()[key]; got != loop.ReasonOutOfScope {
		t.Fatalf("dead letters %v, want %s dead-lettered as out-of-scope", r.deadLetters(), key)
	}
}

func TestEvents_MalformedAndForeignWorkIsDeadLettered_SEC1(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	for i, payload := range []string{
		`{"v":2,"forge":"fake","delivery_id":"d","hint":{"event":"issues","installation_id":"inst-1","repository_id":"r1","subject":{}}}`,
		`{"v":1,"forge":"other","delivery_id":"d","hint":{"event":"issues","installation_id":"inst-1","repository_id":"r1","subject":{}}}`,
		`{"v":1,"forge":"fake","delivery_id":"d","extra":1,"hint":{"event":"issues","installation_id":"inst-1","subject":{}}}`,
		`{"v":1,"v":1,"forge":"fake","delivery_id":"d","hint":{"event":"issues","installation_id":"inst-1","subject":{}}}`,
		`{"v":1,"forge":"fake","delivery_id":"d","hint":{"event":"made-up","installation_id":"inst-1","subject":{}}}`,
	} {
		enqueue(t, r.st, store.WorkItem{Key: fmt.Sprintf("delivery/fake/sha256-bad%d", i), Kind: "forge-event", Payload: []byte(payload)})
	}
	r.drain()
	r.clock.Advance(24 * time.Hour)
	if n := r.drain(); n != 0 {
		t.Fatalf("%d malformed items were retried instead of dead-lettered", n)
	}
}

// drainOne runs one Step.
func (r *rig) drainOne() int {
	r.t.Helper()
	n, err := r.lp.Step(r.t.Context())
	if err != nil {
		r.t.Error(err)
	}
	return n
}

func TestEvents_ForgeForbiddenDeadLetterKeepsSubjectDirty(t *testing.T) { // SEC-3, PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, func(o *rigOpts) { gated(&rd)(o); o.refusal = 2 })
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		rd.set(func(g *gatedReader) { g.err = fmt.Errorf("get comment: %w", forge.ErrForbidden) })
		for range 3 {
			r.drain()
			r.clock.Advance(time.Hour)
		}
		rd.set(func(g *gatedReader) {
			if g.calls != 1 {
				t.Errorf("re-read attempts = %d, want 1", g.calls)
			}
		})
		var reasons []string
		for _, reason := range r.deadLetters() {
			reasons = append(reasons, reason)
		}
		if diff := cmp.Diff([]string{loop.ReasonForgeForbidden}, reasons); diff != "" {
			t.Fatalf("dead letters (-want +got):\n%s", diff)
		}
		s := r.subject(c.ID)
		if s.Outstanding != "" || !s.Dirty() {
			t.Fatalf("subject = %+v, want nothing outstanding but still dirty", s)
		}
		for i, want := range []int{0, 0, 1} { // two passes of cooldown, then the fresh re-read with no new webhook
			if n, err := r.events.Repair(t.Context()); err != nil || n != want {
				t.Fatalf("Repair pass %d = %d, %v, want %d", i+1, n, err, want)
			}
		}
		rd.set(func(g *gatedReader) { g.err = nil }) // the owner accepted the grant
		r.drain()
		if s = r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
			t.Fatalf("after the fake stopped refusing: %+v, want settled", s)
		}
	})
}

func TestEvents_ForgeForbiddenCooldownDoesNotDelayWebhook(t *testing.T) { // SEC-3, PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, gated(&rd))
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		rd.set(func(g *gatedReader) { g.err = fmt.Errorf("get comment: %w", forge.ErrForbidden) })
		for range 3 {
			r.drain()
			r.clock.Advance(time.Hour)
		}
		if s := r.subject(c.ID); s.Outstanding != "" || !s.Dirty() {
			t.Fatalf("subject = %+v, want dirty with nothing outstanding", s)
		}
		r.deliver("d2", c)
		r.drainOne() // the delivery enqueues a re-read at once, with no Repair call
		s := r.subject(c.ID)
		if s.Outstanding == "" || s.Allocated != 2 {
			t.Fatalf("after a new webhook: %+v, want a fresh re-read outstanding", s)
		}
	})
}

func TestEvents_DeliveryCoalescedIntoForbiddenRereadRunsAtOnce(t *testing.T) { // PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, gated(&rd))
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		if n := r.drainOne(); n != 1 { // the delivery: wanted 1, reread /1 outstanding
			t.Fatalf("ran %d", n)
		}
		gate, entered := make(chan struct{}), make(chan struct{}, 1)
		rd.set(func(g *gatedReader) {
			g.gate, g.entered = gate, entered
			g.err = fmt.Errorf("get comment: %w", forge.ErrForbidden)
		})
		done := make(chan int, 1)
		go func() { done <- r.drainOne() }() // the re-read: snapshot wanted=1, then blocks before it is refused
		<-entered
		r.deliver("d2", c)
		rd.set(func(g *gatedReader) { g.gate = nil })
		if n, err := r.lp.Step(t.Context()); err != nil || n != 1 {
			t.Fatalf("second delivery: ran %d (%v)", n, err)
		}
		if mid := r.subject(c.ID); mid.Wanted != 2 || mid.Allocated != 1 {
			t.Fatalf("the second delivery was not coalesced: %+v", mid)
		}
		close(gate)
		<-done
		s := r.subject(c.ID)
		key2 := "reread/fake/" + string(r.repo) + "/comment/" + c.ID + "/2"
		if s.Allocated != 2 || s.Outstanding != key2 {
			t.Fatalf("after the dead letter: %+v, want successor %q outstanding with no Repair call", s, key2)
		}
		// No cooldown was recorded, and the successor settles the subject once the forge answers.
		rd.set(func(g *gatedReader) { g.err = nil })
		r.drain()
		if s = r.subject(c.ID); s.Dirty() {
			t.Fatalf("after recovery: %+v, want settled", s)
		}
	})
}

func TestEvents_ForgeNotFoundDeadLetterCoolsDown(t *testing.T) { // PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		// A comment that is not found counts as deleted, so the re-read of an issue carries the refusal.
		fr := &issueReader{err: fmt.Errorf("get issue: %w", forge.ErrNotFound)}
		r := newRig(t, mk, func(o *rigOpts) {
			withIssues(fr, nil)(o)
			o.refusal = 2
			o.cfg = loop.Config{MaxAttempts: 2, BackoffBase: time.Second, BackoffMax: time.Second}
		})
		r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
		for range 6 {
			r.drain()
			r.clock.Advance(time.Hour)
		}
		var reasons []string
		for _, reason := range r.deadLetters() {
			reasons = append(reasons, reason)
		}
		if diff := cmp.Diff([]string{loop.ReasonForgeNotFound}, reasons); diff != "" {
			t.Fatalf("dead letters (-want +got):\n%s", diff)
		}
		for i, want := range []int{0, 0, 1} {
			if n, err := r.events.Repair(t.Context()); err != nil || n != want {
				t.Fatalf("Repair pass %d = %d, %v, want %d", i+1, n, err, want)
			}
		}
	})
}

func TestEvents_MaxAttemptsDeadLetterHasNoCooldown(t *testing.T) { // PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, func(o *rigOpts) {
			gated(&rd)(o)
			o.refusal = 5
			o.cfg = loop.Config{MaxAttempts: 2, BackoffBase: time.Second, BackoffMax: time.Second}
		})
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		rd.set(func(g *gatedReader) { g.err = fmt.Errorf("list: %w", forge.ErrIncomplete) })
		for range 6 {
			r.drain()
			r.clock.Advance(time.Hour)
		}
		if n, err := r.events.Repair(t.Context()); err != nil || n != 1 {
			t.Fatalf("first Repair = %d, %v, want 1: a transient failure is not cooled down", n, err)
		}
	})
}

// refusalCoolingRig dead-letters a comment's subject as forge-forbidden, which starts a five-pass repair cooldown.
func refusalCoolingRig(t *testing.T, mk storeMaker) (*rig, *gatedReader, forge.Comment) {
	t.Helper()
	var rd *gatedReader
	r := newRig(t, mk, func(o *rigOpts) {
		gated(&rd)(o)
		o.refusal = 5
		o.cfg = loop.Config{MaxAttempts: 2, BackoffBase: time.Second, BackoffMax: time.Second}
	})
	c := r.comment(r.alice, "hello")
	r.deliver("d1", c)
	rd.set(func(g *gatedReader) { g.err = fmt.Errorf("get comment: %w", forge.ErrForbidden) })
	for range 4 {
		r.drain()
		r.clock.Advance(time.Hour)
	}
	if s := r.subject(c.ID); s.Outstanding != "" || !s.Dirty() {
		t.Fatalf("subject = %+v, want dirty with nothing outstanding after the forbidden dead letter", s)
	}
	return r, rd, c
}

// failTransiently delivers the comment again and fails its re-reads until it dead-letters as max-attempts.
func failTransiently(r *rig, rd *gatedReader, c forge.Comment, delivery string) {
	r.t.Helper()
	rd.set(func(g *gatedReader) { g.err = fmt.Errorf("list: %w", forge.ErrIncomplete) })
	r.deliver(delivery, c)
	for range 6 {
		r.drain()
		r.clock.Advance(time.Hour)
	}
	if s := r.subject(c.ID); s.Outstanding != "" || !s.Dirty() {
		r.t.Fatalf("subject = %+v, want dirty with nothing outstanding after the max-attempts dead letter", s)
	}
}

func TestEvents_SuccessfulRereadEndsRefusalCooldown(t *testing.T) { // PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, rd, c := refusalCoolingRig(t, mk)
		key := r.key(c.ID)
		if !loop.Cooling(r.events, key) {
			t.Fatal("no cooldown after the forbidden dead letter")
		}
		rd.set(func(g *gatedReader) { g.err = nil })
		r.deliver("d2", c)
		r.drain()
		if s := r.subject(c.ID); s.Outstanding != "" || s.Dirty() {
			t.Fatalf("subject = %+v, want the successful re-read to settle it", s)
		}
		if loop.Cooling(r.events, key) {
			t.Fatal("cooldown survived the successful re-read")
		}
		failTransiently(r, rd, c, "d3")
		if n, err := r.events.Repair(t.Context()); err != nil || n != 1 {
			t.Fatalf("Repair = %d, %v, want 1: no stale cooldown skip", n, err)
		}
	})
}

func TestEvents_MaxAttemptsAfterForbiddenEndsRefusalCooldown(t *testing.T) { // PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, rd, c := refusalCoolingRig(t, mk)
		failTransiently(r, rd, c, "d2")
		if n, err := r.events.Repair(t.Context()); err != nil || n != 1 {
			t.Fatalf("Repair = %d, %v, want 1: no stale cooldown skip", n, err)
		}
	})
}

func TestEvents_ForgeInvalidDeadLetterSettlesSubject(t *testing.T) { // SEC-3, PIP-2
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		var rd *gatedReader
		r := newRig(t, mk, gated(&rd))
		c := r.comment(r.alice, "hello")
		r.deliver("d1", c)
		rd.set(func(g *gatedReader) { g.err = fmt.Errorf("get comment: %w", forge.ErrInvalid) })
		for range 3 {
			r.drain()
			r.clock.Advance(time.Hour)
		}
		s := r.subject(c.ID)
		if s.Outstanding != "" || s.Dirty() {
			t.Fatalf("subject = %+v, want a forge-invalid dead letter to settle it", s)
		}
		if n, err := r.events.Repair(t.Context()); err != nil || n != 0 {
			t.Fatalf("Repair = %d, %v, want nothing scheduled", n, err)
		}
	})
}
