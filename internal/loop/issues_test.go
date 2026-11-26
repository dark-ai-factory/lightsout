// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// issueReader is a fake loop.IssueRereader: it records the numbers it was asked to re-read and runs onAct in the
// loop's transaction.
type issueReader struct {
	mu    sync.Mutex
	calls []int
	acted int
	err   error
}

func (f *issueReader) RereadIssue(_ context.Context, _ forge.RepoID, number int) (func(context.Context, store.Txn) error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, number)
	if f.err != nil {
		return nil, f.err
	}
	return func(context.Context, store.Txn) error {
		f.mu.Lock()
		f.acted++
		f.mu.Unlock()
		return nil
	}, nil
}

func (f *issueReader) numbers() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// issueHandler is a fake loop.IssueHandler.
type issueHandler struct {
	mu    sync.Mutex
	calls []loop.IssueCommand
	err   error
	nilFn bool
	fn    func(context.Context, store.Txn) error
}

func (h *issueHandler) HandleIssueCommand(_ context.Context, cmd loop.IssueCommand) (func(context.Context, store.Txn) error, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, cmd)
	if h.err != nil || h.nilFn {
		return nil, h.err
	}
	return func(ctx context.Context, tx store.Txn) error {
		if h.fn == nil {
			return nil
		}
		return h.fn(ctx, tx)
	}, nil
}

func (h *issueHandler) called() []loop.IssueCommand {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

func withIssues(f loop.IssueRereader, h loop.IssueHandler) func(*rigOpts) {
	return func(o *rigOpts) {
		o.issues = f
		if h != nil {
			o.iverbs = []loop.IssueVerb{{Name: "confirm", Operation: authz.OpConfirmClassification, Handler: h}}
		}
	}
}

func (r *rig) subjectOf(key store.SubjectKey) (store.Subject, bool) {
	r.t.Helper()
	var s store.Subject
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		s, gerr = tx.GetSubject(ctx, key)
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return s, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return s, true
}

func (r *rig) issuesHint(sub forge.EventSubject) forge.EventHint {
	return forge.EventHint{Event: "issues", Action: "edited", InstallationID: installation, RepositoryID: string(r.repo), Subject: sub}
}

func (r *rig) wantSettled() {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		dirty, derr := tx.DirtySubjects(ctx, store.SubjectKey{}, 100)
		if derr != nil {
			return derr
		}
		if len(dirty) != 0 {
			return fmt.Errorf("dirty subjects: %+v", dirty)
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func TestSubjectKey_IssuesKeyedByNumber(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t, memOnly, nil)
	tests := []struct {
		name     string
		event    string
		sub      forge.EventSubject
		wantType string
		wantID   string
	}{
		{"number and id", "issues", forge.EventSubject{ID: "900", Number: "5"}, "issue", "n5"},
		{"number only", "issues", forge.EventSubject{Number: "12"}, "issue", "n12"},
		{"id only keeps the id key", "issues", forge.EventSubject{ID: "901"}, "issue", "901"},
		{"zero number falls back to the id", "issues", forge.EventSubject{ID: "902", Number: "0"}, "issue", "902"},
		{"signed number falls back to the id", "issues", forge.EventSubject{ID: "903", Number: "-4"}, "issue", "903"},
		{"leading zero falls back to the id", "issues", forge.EventSubject{ID: "904", Number: "05"}, "issue", "904"},
		{"text number falls back to the id", "issues", forge.EventSubject{ID: "905", Number: "5x"}, "issue", "905"},
		{"sub-issues are their own type", "sub_issues", forge.EventSubject{ID: "906", Number: "7"}, "sub-issue", "906"},
	}
	for i, tt := range tests {
		r.deliverHint("d"+strconv.Itoa(i), func() forge.EventHint {
			h := r.issuesHint(tt.sub)
			h.Event = tt.event
			return h
		}())
	}
	r.drain()
	for _, tt := range tests {
		key := store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: tt.wantType, ID: tt.wantID}
		if _, ok := r.subjectOf(key); !ok {
			t.Errorf("%s: no subject %s", tt.name, key)
		}
	}
	if got, want := loop.IssueSubject(forgeName, r.repo, 5), (store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "issue", ID: "n5"}); got != want {
		t.Errorf("IssueSubject = %+v, want %+v", got, want)
	}
}

// Subjects from before intake enter safely: a database-ID key, a settled placeholder, an ID-only hint and a decoded
// sub_issues hint are never read by number, and only the number-keyed hint reaches the re-reader. NFR-5.
func TestUpgrade_IssueSubjectsLegacyAndSubIssues(t *testing.T) {
	t.Parallel()
	fr := &issueReader{}
	r := newRig(t, memOnly, withIssues(fr, nil))
	legacy := store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "issue", ID: "9000"}
	placeholder := store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "issue", ID: "9001"}
	workKey := "reread/" + legacy.String() + "/1"
	payload, err := json.Marshal(map[string]any{"v": 1, "subject": legacy})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		if _, perr := tx.PutSubject(ctx, store.Subject{Key: legacy, Wanted: 1, Allocated: 1, Outstanding: workKey}, 0); perr != nil {
			return perr
		}
		if _, perr := tx.PutSubject(ctx, store.Subject{Key: placeholder, Wanted: 1, Done: 1, Allocated: 1}, 0); perr != nil {
			return perr
		}
		return tx.Enqueue(ctx, store.WorkItem{Key: workKey, Kind: loop.KindReread, Payload: payload})
	}); err != nil {
		t.Fatal(err)
	}
	r.deliverHint("idonly", r.issuesHint(forge.EventSubject{ID: "9002"}))
	sub := r.issuesHint(forge.EventSubject{ID: "9003", Number: "6"})
	sub.Event = "sub_issues"
	r.deliverHint("subissue", sub)
	r.deliverHint("numbered", r.issuesHint(forge.EventSubject{ID: "9004", Number: "5"}))
	r.drain()
	if diff := cmp.Diff([]int{5}, fr.numbers()); diff != "" {
		t.Errorf("re-read numbers (-want +got):\n%s", diff)
	}
	r.wantSettled()
	if got := r.deadLetters(); len(got) != 0 {
		t.Errorf("dead letters %v, want none", got)
	}
	for _, id := range []string{"9000", "9001", "9002"} {
		s, ok := r.subjectOf(store.SubjectKey{Forge: forgeName, Repo: string(r.repo), Type: "issue", ID: id})
		if !ok || s.Dirty() || s.Outstanding != "" {
			t.Errorf("issue/%s = %+v, %v: want settled", id, s, ok)
		}
	}
}

func TestWantReread_Coalesces(t *testing.T) {
	t.Parallel()
	r := newRig(t, memOnly, nil)
	key := loop.IssueSubject(forgeName, r.repo, 5)
	for range 3 {
		if err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error { return loop.WantReread(ctx, tx, key) }); err != nil {
			t.Fatal(err)
		}
	}
	s, ok := r.subjectOf(key)
	if !ok || s.Wanted != 3 || s.Allocated != 1 || s.Outstanding != "reread/"+key.String()+"/1" {
		t.Fatalf("subject = %+v, %v: want wanted 3, one re-read allocated", s, ok)
	}
	r.drain()
	if s, _ = r.subjectOf(key); s.Dirty() || s.Outstanding != "" || s.Allocated != 1 {
		t.Fatalf("after the re-read subject = %+v", s)
	}
}

func TestEvents_IssueRereadDispatch(t *testing.T) {
	t.Parallel()
	t.Run("enabled", func(t *testing.T) {
		t.Parallel()
		fr := &issueReader{}
		r := newRig(t, memOnly, withIssues(fr, nil))
		r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
		r.drain()
		if diff := cmp.Diff([]int{5}, fr.numbers()); diff != "" {
			t.Errorf("numbers (-want +got):\n%s", diff)
		}
		if fr.acted != 1 {
			t.Errorf("the returned function ran %d times, want once", fr.acted)
		}
	})
	t.Run("an error is retried not settled", func(t *testing.T) {
		t.Parallel()
		fr := &issueReader{err: errors.New("forge down")}
		r := newRig(t, memOnly, withIssues(fr, nil))
		r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
		r.drain()
		s, _ := r.subjectOf(loop.IssueSubject(forgeName, r.repo, 5))
		if !s.Dirty() {
			t.Errorf("subject %+v settled although the re-read failed", s)
		}
	})
	t.Run("nil Issues stays a placeholder", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, memOnly, nil)
		r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
		r.drain()
		r.wantSettled()
		s, ok := r.subjectOf(loop.IssueSubject(forgeName, r.repo, 5))
		if !ok || s.Done != 1 {
			t.Errorf("subject = %+v, %v: want settled by the placeholder", s, ok)
		}
	})
}

func TestEvents_NoCommandCommentWantsIssueReread(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		mod  func(*rigOpts)
		want bool
	}{
		{"plain conversation", "this sounds good", nil, true},
		{"bad syntax", "/lightsout  confirm", nil, false},
		{"unknown verb", "/lightsout nonsuch " + "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", nil, false},
		{"bad arguments", "/lightsout confirm xyz", nil, false},
		{"a command", "/lightsout confirm " + "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", nil, false},
		{"rate limited", "/lightsout confirm " + "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", func(o *rigOpts) {
			o.router.PerPrincipal = loop.Limit{Burst: 1, Every: 24 * time.Hour}
			o.router.MaxDeferral = time.Nanosecond
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fr := &issueReader{}
			h := &issueHandler{}
			r := newRig(t, memOnly, func(o *rigOpts) {
				withIssues(fr, h)(o)
				if tt.mod != nil {
					tt.mod(o)
				}
			})
			if tt.name == "rate limited" {
				r.run("spend", r.comment(r.alice, "/lightsout confirm "+"b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"))
				fr.mu.Lock()
				fr.calls = nil
				fr.mu.Unlock()
			}
			r.run("d1", r.comment(r.alice, tt.body))
			got := len(fr.numbers()) > 0
			if got != tt.want {
				t.Errorf("issue re-read requested = %v, want %v (calls %v)", got, tt.want, fr.numbers())
			}
			if tt.want && !slices.Equal(fr.numbers(), []int{r.issue.Number}) {
				t.Errorf("re-read numbers %v, want the comment's issue %d", fr.numbers(), r.issue.Number)
			}
		})
	}
}

func TestRouter_IssueVerbOnPullRequestRefused(t *testing.T) { // INT-1, WI-12a
	t.Parallel()
	h := &issueHandler{}
	r := newRig(t, memOnly, withIssues(&issueReader{}, h))
	pr := r.pullRequest()
	c := r.commentOn(pr.Number, r.alice, "/lightsout confirm "+r.rev)
	r.deliverPR("d1", c, pr)
	r.drain()
	if n := len(h.called()); n != 0 {
		t.Fatalf("handler called %d times for a pull request", n)
	}
	if r.denialHead().Seq != 0 || r.decisionHead().Seq != 0 || len(r.deadLetters()) != 0 {
		t.Fatalf("something was audited or dead-lettered: denials %v, decisions %v, dead %v", r.denialHead(), r.decisionHead(), r.deadLetters())
	}
	// On a plain issue the same verb reaches the handler with the decision the router built.
	c2 := r.comment(r.alice, "/lightsout confirm "+r.rev)
	r.run("d2", c2)
	calls := h.called()
	if len(calls) != 1 {
		t.Fatalf("handler called %d times for the issue, want 1", len(calls))
	}
	want := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(r.repo)},
		Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: string(r.repo), ID: r.issue.NodeID},
	}
	got := calls[0]
	if diff := cmp.Diff(want, got.Decision.Location); diff != "" {
		t.Errorf("location (-want +got):\n%s", diff)
	}
	if got.Issue.NodeID != r.issue.NodeID || got.Comment.ID != c2.ID || got.Decision.Operation != authz.OpConfirmClassification ||
		got.Command.Verb != "confirm" || got.Command.Revision != r.rev {
		t.Errorf("command = %+v", got)
	}
}

func TestRouter_IssueVerbDenialRefused(t *testing.T) {
	t.Parallel()
	denied := &issueHandler{fn: func(context.Context, store.Txn) error {
		return fmt.Errorf("authorize: %w", &authz.DeniedError{Reason: authz.ReasonNoRole})
	}}
	r := newRig(t, memOnly, withIssues(&issueReader{}, denied))
	c := r.comment(r.alice, "/lightsout confirm "+r.rev)
	r.run("d1", c)
	if s := r.subject(c.ID); s.Dirty() || s.Outstanding != "" {
		t.Fatalf("subject = %+v, want settled by the fallback", s)
	}
	if dl := r.deadLetters(); len(dl) != 0 {
		t.Fatalf("dead letters %v: a refusal is not a failure", dl)
	}
	// A refusal by the handler before the transaction is no action either.
	refused := &issueHandler{err: fmt.Errorf("%w: nothing", loop.ErrRefused)}
	r2 := newRig(t, memOnly, withIssues(&issueReader{}, refused))
	r2.run("d1", r2.comment(r2.alice, "/lightsout confirm "+r2.rev))
	if dl := r2.deadLetters(); len(dl) != 0 {
		t.Fatalf("dead letters %v for a handler refusal", dl)
	}
	// A handler with no function is a permanent failure.
	none := &issueHandler{nilFn: true}
	r3 := newRig(t, memOnly, withIssues(&issueReader{}, none))
	c3 := r3.comment(r3.alice, "/lightsout confirm "+r3.rev)
	r3.run("d1", c3)
	if dl := r3.deadLetters(); len(dl) != 1 {
		t.Fatalf("dead letters %v, want one for a handler that returned no function", dl)
	}
}

func TestRouter_IssueVerbDuplicateName(t *testing.T) {
	t.Parallel()
	h := &issueHandler{}
	base := loop.RouterDeps{Authz: nil, Logger: slog.New(slog.DiscardHandler)}
	r := newRig(t, memOnly, nil)
	base.Authz, base.Reader, base.Now = indirectAuthz{r: r}, r.fg, time.Now
	verb := loop.Verb{Name: "confirm", Operation: authz.OpConfirmClassification, Apply: func(_ context.Context, row store.Row, _ authz.Grant) (store.Row, error) { return row, nil }}
	iv := loop.IssueVerb{Name: "confirm", Operation: authz.OpConfirmClassification, Handler: h}
	cv := loop.ChangeVerb{Name: "confirm", Operation: authz.OpActivateContract, Handler: &changeHandler{}}
	tests := []struct {
		name string
		mod  func(*loop.RouterDeps)
	}{
		{"with a verb", func(d *loop.RouterDeps) { d.Verbs, d.IssueVerbs = []loop.Verb{verb}, []loop.IssueVerb{iv} }},
		{"with a change verb", func(d *loop.RouterDeps) { d.ChangeVerbs, d.IssueVerbs = []loop.ChangeVerb{cv}, []loop.IssueVerb{iv} }},
		{"twice", func(d *loop.RouterDeps) { d.IssueVerbs = []loop.IssueVerb{iv, iv} }},
		{"bad name", func(d *loop.RouterDeps) {
			d.IssueVerbs = []loop.IssueVerb{{Name: "Bad", Operation: iv.Operation, Handler: h}}
		}},
		{"no handler", func(d *loop.RouterDeps) { d.IssueVerbs = []loop.IssueVerb{{Name: "x", Operation: iv.Operation}} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := base
			tt.mod(&d)
			if _, err := loop.NewRouter(d, loop.RouterConfig{Forge: forgeName}); err == nil {
				t.Fatal("NewRouter accepted it")
			}
		})
	}
}

func TestNewRouter_RejectsControlOnNonControlOperation(t *testing.T) { // SEC-6 INT-1
	t.Parallel()
	h := &issueHandler{}
	r := newRig(t, memOnly, nil)
	base := loop.RouterDeps{Authz: indirectAuthz{r: r}, Reader: r.fg, Now: time.Now, Logger: slog.New(slog.DiscardHandler)}
	exempt := func(context.Context, forge.Comment) (bool, error) { return true, nil }
	tests := []struct {
		name string
		verb loop.IssueVerb
	}{
		{"control on the intake operation", loop.IssueVerb{Name: "x", Operation: authz.OpConfirmClassification, Handler: h, Control: true}},
		{"control with exempt on another operation", loop.IssueVerb{Name: "x", Operation: authz.OpConfirmClassification, Handler: h, Control: true, Exempt: exempt}},
		{"exempt without control", loop.IssueVerb{Name: "x", Operation: authz.OpHalt, Handler: h, Exempt: exempt}},
		{"exempt without control on another operation", loop.IssueVerb{Name: "x", Operation: authz.OpConfirmClassification, Handler: h, Exempt: exempt}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := base
			d.IssueVerbs = []loop.IssueVerb{tt.verb}
			if _, err := loop.NewRouter(d, loop.RouterConfig{Forge: forgeName}); err == nil {
				t.Fatal("NewRouter accepted it")
			}
		})
	}
}
