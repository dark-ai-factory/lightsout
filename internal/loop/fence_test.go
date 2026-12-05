// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// fakeFence is a switchable loop.Fence.
type fakeFence struct {
	mu      sync.Mutex
	halted  bool
	err     error
	now, tx int
	// splitTx makes the in-transaction read answer txHalted, whatever HaltedNow says.
	splitTx  bool
	txHalted bool
	// afterNow runs after each HaltedNow answers, to move the state between the pre-check and the transaction.
	afterNow func(*fakeFence)
}

// set moves the state and makes it readable again.
func (f *fakeFence) set(halted bool) {
	f.mu.Lock()
	f.halted, f.err = halted, nil
	f.mu.Unlock()
}

func (f *fakeFence) Halted(context.Context, store.Txn) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tx++
	if f.splitTx {
		return f.txHalted, f.err
	}
	return f.halted, f.err
}

func (f *fakeFence) HaltedNow(context.Context) (bool, error) {
	f.mu.Lock()
	f.now++
	halted, err, hook := f.halted, f.err, f.afterNow
	f.mu.Unlock()
	if hook != nil {
		hook(f)
	}
	return halted, err
}

func (f *fakeFence) counts() (now, tx int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now, f.tx
}

// issueCounter counts GetIssue calls.
type issueCounter struct {
	loop.Reader
	mu sync.Mutex
	n  int
}

func (c *issueCounter) GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.Reader.GetIssue(ctx, repo, number)
}

func (c *issueCounter) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// probeAttempts leases whatever is ready and reports the attempts of every item, then lets the leases lapse.
func (r *rig) probeAttempts() map[string]int {
	r.t.Helper()
	ls, err := r.st.Lease(r.t.Context(), "probe", 100, time.Minute)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]int{}
	for _, l := range ls {
		out[l.Key] = l.Attempts
	}
	r.clock.Advance(2 * time.Minute)
	return out
}

func issueRereadRig(t *testing.T, mk storeMaker, fence loop.Fence, fr loop.IssueRereader, mod ...func(*rigOpts)) *rig {
	t.Helper()
	return newRig(t, mk, func(o *rigOpts) {
		o.issues, o.fence, o.recheck = fr, fence, 30*time.Second
		o.cfg = loop.Config{MaxAttempts: 3, BackoffBase: time.Second, BackoffMax: time.Second}
		for _, m := range mod {
			m(o)
		}
	})
}

func TestEvents_HaltedDefersIssueReread(t *testing.T) { // SEC-6
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		fence := &fakeFence{halted: true}
		fr := &issueReader{}
		var rd *issueCounter
		r := issueRereadRig(t, mk, fence, fr, func(o *rigOpts) {
			o.reader = func(in loop.Reader) loop.Reader { rd = &issueCounter{Reader: in}; return rd }
		})
		r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
		const maxAttempts = 3
		for range 3 * maxAttempts {
			r.drain()
			r.clock.Advance(time.Minute)
		}
		if got := fr.numbers(); len(got) != 0 {
			t.Fatalf("RereadIssue ran %v while halted", got)
		}
		if rd.calls() != 0 {
			t.Fatalf("%d forge reads while halted", rd.calls())
		}
		for key, attempts := range r.probeAttempts() {
			if attempts != 0 {
				t.Errorf("%s has %d attempts after halted rounds, want 0", key, attempts)
			}
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v, want none", dead)
		}
		fence.set(false)
		r.clock.Advance(time.Minute)
		r.drain()
		if got := fr.numbers(); len(got) != 1 || got[0] != 5 {
			t.Fatalf("after the fence cleared RereadIssue calls = %v, want [5]", got)
		}
		r.wantSettled()
	})
}

func TestEvents_HaltCommittedAfterPrecheckRollsBack(t *testing.T) { // SEC-6
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		fence := &fakeFence{}
		fence.afterNow = func(f *fakeFence) { f.set(true) } // the halt commits right after the pre-check
		fr := &issueReader{}
		r := issueRereadRig(t, mk, fence, fr)
		r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
		r.drain()
		if fr.acted != 0 {
			t.Fatalf("the issue action ran %d times after a halt committed", fr.acted)
		}
		s, _ := r.subjectOf(loop.IssueSubject(forgeName, r.repo, 5))
		if !s.Dirty() || s.Outstanding == "" {
			t.Fatalf("subject %+v, want the re-read still owed", s)
		}
		if _, tx := fence.counts(); tx == 0 {
			t.Fatal("the fence was not re-checked inside the transaction")
		}
		for key, attempts := range r.probeAttempts() {
			if attempts != 0 {
				t.Errorf("%s has %d attempts, want 0", key, attempts)
			}
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v", dead)
		}
		fence.afterNow = nil
		fence.set(false)
		r.clock.Advance(time.Minute)
		r.drain()
		if fr.acted != 1 {
			t.Fatalf("after the resume the action ran %d times, want 1", fr.acted)
		}
	})
}

func TestEvents_FenceErrorDefers(t *testing.T) { // SEC-6
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		fence := &fakeFence{err: errors.New("db down: secret-text")}
		fr := &issueReader{}
		r := issueRereadRig(t, mk, fence, fr)
		r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
		for range 9 {
			r.drain()
			r.clock.Advance(time.Minute)
		}
		if got := fr.numbers(); len(got) != 0 {
			t.Fatalf("RereadIssue ran %v with an unreadable fence", got)
		}
		if dead := r.deadLetters(); len(dead) != 0 {
			t.Fatalf("dead letters %v, want none: an unreadable fence defers", dead)
		}
		logs := r.logs.String()
		if !strings.Contains(logs, "fence_unreadable") || strings.Contains(logs, "secret-text") {
			t.Fatalf("log lacks fence_unreadable or leaks the error text:\n%s", logs)
		}
		fence.set(false)
		r.drain()
		if got := fr.numbers(); len(got) != 1 {
			t.Fatalf("after the fence became readable RereadIssue calls = %v", got)
		}
	})
}

func TestEvents_NilFenceUnchanged(t *testing.T) {
	t.Parallel()
	fr := &issueReader{}
	r := newRig(t, memOnly, withIssues(fr, nil))
	r.deliverHint("d1", r.issuesHint(forge.EventSubject{ID: "9", Number: "5"}))
	r.drain()
	if got := fr.numbers(); len(got) != 1 || fr.acted != 1 {
		t.Fatalf("calls %v, acted %d: want one run", got, fr.acted)
	}
	r.wantSettled()
	log, _ := newLogger()
	if _, err := loop.NewEvents(loop.EventsDeps{Store: r.st, Scope: r.scope, Reader: r.fg, Commands: r.router, Logger: log},
		loop.EventsConfig{Forge: forgeName, InstallationID: installation, FenceRecheck: -1}); err == nil {
		t.Error("a negative FenceRecheck was accepted")
	}
}

func TestNewEvents_NegativeRefusalRepairPassesRejected(t *testing.T) { // PIP-2
	t.Parallel()
	r := newRig(t, memOnly, nil)
	log, _ := newLogger()
	if _, err := loop.NewEvents(loop.EventsDeps{Store: r.st, Scope: r.scope, Reader: r.fg, Commands: r.router, Logger: log},
		loop.EventsConfig{Forge: forgeName, InstallationID: installation, RefusalRepairPasses: -1}); err == nil {
		t.Error("a negative RefusalRepairPasses was accepted")
	}
}

// haltRig is a rig whose router has a non-control issue verb "confirm", a change verb "activate" and a control
// issue verb "pause", all with recording handlers.
type haltRig struct {
	*rig
	fence   *fakeFence
	confirm *issueHandler
	pause   *issueHandler
	change  *changeHandler
	issues  *issueCounter
	// exemptOn is the number of the issue where the control verb is exempt from the repository bucket, as the halt
	// service's control issue is.
	exemptOn int
	// exemptErr, when set, is what Exempt returns. Tests that set it route synchronously.
	exemptErr error
}

func newHaltRig(t *testing.T, fence *fakeFence, mod ...func(*rigOpts)) *haltRig {
	t.Helper()
	h := &haltRig{fence: fence, confirm: &issueHandler{}, pause: &issueHandler{}, change: &changeHandler{}}
	h.rig = newRig(t, memOnly, func(o *rigOpts) {
		o.fence, o.recheck = fence, 30*time.Second
		o.cfg = loop.Config{MaxAttempts: 3, BackoffBase: time.Second, BackoffMax: time.Second}
		o.iverbs = []loop.IssueVerb{
			{Name: "confirm", Operation: authz.OpConfirmClassification, Handler: h.confirm},
			{
				Name: "pause", Operation: authz.OpHalt, Handler: h.pause, Control: true,
				Exempt: func(_ context.Context, c forge.Comment) (bool, error) {
					if h.exemptErr != nil {
						return false, h.exemptErr
					}
					return c.Issue == h.exemptOn, nil
				},
			},
		}
		o.changes = []loop.ChangeVerb{{Name: "activate", Operation: authz.OpActivateContract, Handler: h.change}}
		o.reader = func(in loop.Reader) loop.Reader { h.issues = &issueCounter{Reader: in}; return h.issues }
		for _, m := range mod {
			m(o)
		}
	})
	h.exemptOn = h.issue.Number
	return h
}

func TestRouter_HaltedFencedCommandHasNoSideEffects(t *testing.T) { // SEC-6
	t.Parallel()
	fence := &fakeFence{halted: true}
	h := newHaltRig(t, fence, func(o *rigOpts) {
		o.router.PerPrincipal = loop.Limit{Burst: 1, Every: time.Hour}
		o.router.PerRepo = loop.Limit{Burst: 1, Every: time.Hour}
	})
	h.seedRow()
	pr := h.pullRequest()
	c1 := h.comment(h.alice, "/lightsout confirm "+h.rev) // an issue verb
	h.run("d1", c1)
	c2 := h.commentOn(pr.Number, h.alice, "/lightsout activate "+h.rev)
	h.deliverPR("d2", c2, pr)
	c3 := h.comment(h.alice, h.approve()) // a plain Verb
	h.run("d3", c3)
	h.drain()
	if n := h.issues.calls(); n != 0 {
		t.Errorf("%d GetIssue calls while halted", n)
	}
	if n := len(h.confirm.called()) + len(h.change.called()); n != 0 {
		t.Errorf("%d handler calls while halted", n)
	}
	h.wantUnchanged("halted")
	if hd := h.denialHead(); hd.Seq != 0 {
		t.Errorf("denial chain head %+v: a halted command was audited", hd)
	}
	for _, c := range []forge.Comment{c1, c2, c3} {
		if !h.consumable(forgeName + ":issue-comment:" + c.ID) {
			t.Errorf("a halted command consumed its decision ID %s", c.ID)
		}
	}
	// No rate-limit charge: with the fence cleared, a command from the same principal still has its one token.
	fence.set(false)
	h.run("d4", h.comment(h.alice, "/lightsout confirm "+h.rev))
	if n := len(h.confirm.called()); n != 1 {
		t.Fatalf("after the fence cleared the confirm handler ran %d times, want 1 (a halted command spent the token?)", n)
	}
}

func TestRouter_ControlVerbRunsWhileHalted(t *testing.T) { // SEC-6
	t.Parallel()
	fence := &fakeFence{halted: true}
	h := newHaltRig(t, fence)
	h.run("d1", h.comment(h.alice, "/lightsout pause "+h.rev))
	if n := len(h.pause.called()); n != 1 {
		t.Fatalf("the control handler ran %d times while halted, want 1", n)
	}
	if now, _ := fence.counts(); now != 0 {
		t.Errorf("the control verb consulted the fence %d times", now)
	}
}

func TestRouter_ControlVerbSkipsRepoBucket(t *testing.T) { // SEC-6, on the exempt issue
	t.Parallel()
	fence := &fakeFence{}
	h := newHaltRig(t, fence, func(o *rigOpts) {
		o.router.PerRepo = loop.Limit{Burst: 2, Every: time.Hour}
		o.router.PerPrincipal = loop.Limit{Burst: 1, Every: time.Hour}
	})
	h.seedRow()
	for i, a := range h.socks(3) { // other principals exhaust the repository's bucket
		h.run("s"+strconv.Itoa(i), h.comment(a, "/lightsout confirm "+h.rev))
	}
	h.run("ctl1", h.comment(h.alice, "/lightsout pause "+h.rev))
	if n := len(h.pause.called()); n != 1 {
		t.Fatalf("the control verb ran %d times with the repo bucket empty, want 1", n)
	}
	// The principal's own limit still applies: alice's bucket (burst 1) is spent.
	h.run("ctl2", h.comment(h.alice, "/lightsout pause "+h.rev))
	if n := len(h.pause.called()); n != 1 {
		t.Fatalf("a second control command ran (%d calls): the principal limit was skipped", n)
	}
	if !strings.Contains(h.logs.String(), "command_deferred") {
		t.Errorf("no command_deferred in the log:\n%s", h.logs)
	}
}

func TestRouter_ControlVerbReceivesPullRequestComments(t *testing.T) { // SEC-6
	t.Parallel()
	h := newHaltRig(t, &fakeFence{})
	pr := h.pullRequest()
	h.deliverPR("d1", h.commentOn(pr.Number, h.alice, "/lightsout pause "+h.rev), pr)
	h.deliverPR("d2", h.commentOn(pr.Number, h.alice, "/lightsout confirm "+h.rev), pr)
	h.drain()
	calls := h.pause.called()
	if len(calls) != 1 || !calls[0].Issue.IsPullRequest {
		t.Fatalf("the control handler's calls = %+v, want one with the pull request", calls)
	}
	if n := len(h.confirm.called()); n != 0 {
		t.Errorf("a non-control issue verb reached its handler on a pull request (%d)", n)
	}
}

// A control verb is exempt from the repository bucket only on the control issue: elsewhere a flood of principals
// drains the bucket and the verb is deferred or refused like any command (SEC-11).
func TestRouter_ControlVerbOffControlIssueIsRateLimited(t *testing.T) { // SEC-6, SEC-11
	t.Parallel()
	h := newHaltRig(t, &fakeFence{}, func(o *rigOpts) {
		o.router.PerRepo = loop.Limit{Burst: 2, Every: time.Hour}
		o.router.PerPrincipal = loop.Limit{Burst: 5, Every: time.Hour}
	})
	other, err := h.fg.AddIssue(t.Context(), h.repo, h.alice, "elsewhere", "body")
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range h.socks(6) {
		c := h.commentOn(other.Number, a, "/lightsout pause "+h.rev)
		h.deliverHint("f"+strconv.Itoa(i), forge.EventHint{
			Event: "issue_comment", Action: "created", InstallationID: installation, RepositoryID: string(h.repo),
			Subject: forge.EventSubject{ID: c.ID, Number: strconv.Itoa(other.Number)},
		})
	}
	h.drain()
	if n := len(h.pause.called()); n != 2 {
		t.Fatalf("%d control commands ran off the control issue with a repo burst of 2, want 2", n)
	}
	if !strings.Contains(h.logs.String(), "command_deferred") && !strings.Contains(h.logs.String(), "command_refused") {
		t.Errorf("no deferral or refusal in the log:\n%s", h.logs)
	}
}

// A halt that commits after the pre-check, before the transaction, rolls the fenced command back with a deferral that
// has no side effect, no grant and no counted attempt (SEC-6).
func TestRouter_HaltCommittedAfterPrecheckRollsBack(t *testing.T) { // SEC-6
	t.Parallel()
	fence := &fakeFence{splitTx: true, txHalted: true} // HaltedNow says running; the transaction says halted
	h := newHaltRig(t, fence)
	h.seedRow()
	ran := false
	h.confirm.fn = func(context.Context, store.Txn) error { ran = true; return nil }
	c := h.comment(h.alice, "/lightsout confirm "+h.rev)
	fn, _, err := h.router.Route(t.Context(), c, string(h.repo), "work-1")
	if err != nil || fn == nil {
		t.Fatalf("Route = %v, %v, want a function for the transaction", fn != nil, err)
	}
	err = h.st.Tx(t.Context(), fn)
	var re *loop.RetryError
	if !errors.Is(err, loop.ErrHalted) || !errors.As(err, &re) || !re.Deferred {
		t.Fatalf("transaction error = %v, want the ErrHalted deferral that is not counted as an attempt", err)
	}
	if ran {
		t.Error("the handler's function ran after the halt committed")
	}
	h.wantUnchanged("halt after the pre-check")
	if !h.consumable(forgeName + ":issue-comment:" + c.ID) {
		t.Error("the rolled-back command consumed its decision ID")
	}
	if _, tx := fence.counts(); tx != 1 {
		t.Errorf("%d in-transaction fence reads, want 1", tx)
	}
}

// An Exempt error is a plain retryable failure: nothing is charged, no slot is pinned and no issue is read, so a
// config outage cannot get a halt refused or deferred by a bucket it is exempt from (SEC-6, SEC-11).
func TestRouter_ExemptErrorRetriesWithoutCharging(t *testing.T) { // SEC-6 SEC-11
	t.Parallel()
	h := newHaltRig(t, &fakeFence{}, func(o *rigOpts) {
		o.router.PerRepo = loop.Limit{Burst: 1, Every: time.Hour}
		o.router.PerPrincipal = loop.Limit{Burst: 5, Every: time.Hour}
	})
	h.seedRow()
	h.run("sock", h.comment(h.socks(1)[0], "/lightsout confirm "+h.rev)) // the repository's one token
	before := h.issues.calls()
	h.exemptErr = errors.New("config store down")
	c := h.comment(h.alice, "/lightsout pause "+h.rev)
	fn, code, err := h.router.Route(t.Context(), c, string(h.repo), "work-ctl")
	var re *loop.RetryError
	if err == nil || fn != nil || errors.As(err, &re) && re.Deferred {
		t.Fatalf("Route = %v, %v, want a non-deferred error and no function", fn != nil, err)
	}
	if code == loop.ReplyRateLimited {
		t.Errorf("reply %q: a command whose exemption could not be checked was charged", code)
	}
	if n := h.issues.calls() - before; n != 0 {
		t.Errorf("%d GetIssue calls after an Exempt error", n)
	}
	// The exemption now answers: the command is admitted at once, so no charge or slot was left behind.
	h.exemptErr = nil
	fn, code, err = h.router.Route(t.Context(), c, string(h.repo), "work-ctl")
	if err != nil || fn == nil || code != "" {
		t.Fatalf("Route after the error cleared = %v, %q, %v, want admitted with no deferral", fn != nil, code, err)
	}
}
