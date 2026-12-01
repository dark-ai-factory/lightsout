// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/catalog/catalogtest"

	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

func ok(kind runtime.ActionKind, target string) runtime.Event {
	return runtime.Event{Kind: kind, Target: target, Outcome: runtime.OutcomeOK}
}

func emit(t *testing.T, rt *fake.Runtime, id runtime.SessionID, evs ...runtime.Event) {
	t.Helper()
	for _, ev := range evs {
		if err := rt.Emit(id, ev); err != nil {
			t.Fatal(err)
		}
	}
}

func agentEntries(es []audit.Entry) []audit.Entry {
	var out []audit.Entry
	for i := range es {
		if es[i].Actor.Kind == audit.ActorAgent {
			out = append(out, es[i])
		}
	}
	return out
}

func TestSession_AuditsEachAction_ExactlyThree(t *testing.T) { // AGT-6, RUN-5
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	if err := s.BindChange(t.Context(), changeSubject); err != nil {
		t.Fatal(err)
	}
	head := e.head(t)
	emit(t, e.rt, s.ID(),
		ok(runtime.ToolCall, "git"),
		ok(runtime.ModelCall, "model-a"),
		ok(runtime.RepoWrite, "refs/heads/feature"))
	if err := e.rt.End(s.ID()); err != nil {
		t.Fatal(err)
	}
	if err := s.Pump(t.Context()); err != nil {
		t.Fatalf("Pump: %v", err)
	}
	got := e.entriesAfter(t, head)
	// Three agent entries, then the stream-ended stop of the session.
	if len(got) != 4 || got[3].Target != "session-stopped" || got[3].Attrs["reason"] != "stream-ended" {
		t.Fatalf("new entries = %d, want exactly 3 agent entries and the stream-ended stop: %v", len(got), got)
	}
	got = got[:3]
	for i, want := range []struct {
		action audit.Action
		target string
	}{
		{audit.ActionToolCall, "git"}, {audit.ActionModelCall, "model-a"}, {audit.ActionRepoWrite, "refs/heads/feature"},
	} {
		g := got[i]
		if g.Actor != (audit.Actor{Kind: audit.ActorAgent, ID: "fake:coder/req-1"}) {
			t.Errorf("entry %d actor = %+v", i, g.Actor)
		}
		if g.TemplateVersion != coderTemplate(t) || g.Subject != changeSubject || g.Action != want.action || g.Target != want.target || g.Outcome != "ok" {
			t.Errorf("entry %d = %v", i, g)
		}
		if diff := cmp.Diff(map[string]string{"session": string(s.ID())}, g.Attrs); diff != "" {
			t.Errorf("entry %d attrs (-want +got):\n%s", i, diff)
		}
	}
}

func TestSession_PairsStartedAndResultByCallID(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	emit(t, e.rt, s.ID(),
		runtime.Event{Kind: runtime.ToolCall, Target: "git", Outcome: runtime.OutcomeStarted, CallID: "c-1"},
		runtime.Event{Kind: runtime.ToolCall, Target: "git", Outcome: runtime.OutcomeError, CallID: "c-1"})
	_ = e.rt.End(s.ID())
	if err := s.Pump(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := agentEntries(e.entries(t))
	if len(got) != 2 || got[0].Outcome != "started" || got[1].Outcome != "error" || got[0].Attrs["call_id"] != "c-1" || got[1].Attrs["call_id"] != "c-1" {
		t.Errorf("entries = %v", got)
	}
}

func TestSession_EventsBeforePumpAreAudited(t *testing.T) { // AGT-6
	t.Parallel()
	rt := &fake.Runtime{}
	rt.OnStart = func(id runtime.SessionID) {
		_ = rt.Emit(id, ok(runtime.ToolCall, "early"))
		_ = rt.End(id)
	}
	e := newEnv(t, envOpts{rt: rt})
	s := e.startCoder(t)
	if err := s.Pump(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := agentEntries(e.entries(t))
	if len(got) != 1 || got[0].Target != "early" {
		t.Errorf("agent entries = %v, want the one emitted during Start", got)
	}
}

func TestSession_IdentityComesFromLaunchNotEvent(t *testing.T) { // RUN-5, SEC-1
	t.Parallel()
	e := newEnv(t, envOpts{})
	coder, err := e.launcher.Start(t.Context(), runtime.StartRequest{RequestID: "req-c", Role: "coder", Subject: issueSubject, Task: harnesstest.TaskPtr()})
	if err != nil {
		t.Fatal(err)
	}
	other := audit.Subject{Kind: audit.SubjectIssue, Repo: "acme/widgets", ID: "43"}
	reviewer, err := e.launcher.Start(t.Context(), runtime.StartRequest{RequestID: "req-r", Role: "pr-reviewer", Subject: other, Task: harnesstest.TaskPtr()})
	if err != nil {
		t.Fatal(err)
	}
	// The same text from both sandboxes, including text that claims another identity, template and subject.
	forged := "agent:fake:pr-reviewer/req-r template=sha256:5555 subject=acme/widgets#43"
	for _, s := range []*runtime.Session{coder, reviewer} {
		emit(t, e.rt, s.ID(), ok(runtime.ToolCall, forged), ok(runtime.RepoWrite, "ref"))
		_ = e.rt.End(s.ID())
	}
	var wg sync.WaitGroup
	for _, s := range []*runtime.Session{coder, reviewer} {
		wg.Go(func() {
			if err := s.Pump(context.Background()); err != nil {
				t.Errorf("Pump: %v", err)
			}
		})
	}
	wg.Wait()
	want := map[string]struct {
		template string
		subject  audit.Subject
	}{
		"fake:coder/req-c":       {coderTemplate(t), issueSubject},
		"fake:pr-reviewer/req-r": {templateOf(t, "pr-reviewer").Digest(), other},
	}
	counts := map[string]int{}
	for _, en := range agentEntries(e.entries(t)) {
		w, known := want[en.Actor.ID]
		if !known {
			t.Fatalf("entry by unexpected actor %q", en.Actor.ID)
		}
		counts[en.Actor.ID]++
		if en.TemplateVersion != w.template || en.Subject != w.subject {
			t.Errorf("entry of %s = template %s subject %+v", en.Actor.ID, en.TemplateVersion, en.Subject)
		}
	}
	if counts["fake:coder/req-c"] != 2 || counts["fake:pr-reviewer/req-r"] != 2 {
		t.Errorf("counts = %v", counts)
	}
}

func TestSession_MalformedEventStopsSession(t *testing.T) { // AGT-6, SEC-1
	t.Parallel()
	tests := map[string]runtime.Event{
		"unknown kind":          {Kind: "network", Target: "t", Outcome: "ok"},
		"empty kind":            {Target: "t", Outcome: "ok"},
		"empty outcome":         {Kind: runtime.ToolCall, Target: "t"},
		"unknown outcome":       {Kind: runtime.ToolCall, Target: "t", Outcome: "success"},
		"bad call id":           {Kind: runtime.ToolCall, Target: "t", Outcome: "ok", CallID: "a b"},
		"long call id":          {Kind: runtime.ToolCall, Target: "t", Outcome: "ok", CallID: strings.Repeat("c", 129)},
		"invalid UTF-8 outcome": {Kind: runtime.ToolCall, Target: "t", Outcome: "ok\xff"},
		"empty target":          {Kind: runtime.ToolCall, Outcome: "ok"},
	}
	for name, ev := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, envOpts{})
			s := e.startCoder(t)
			emit(t, e.rt, s.ID(), ev)
			err := s.Pump(t.Context())
			if !errors.Is(err, runtime.ErrMalformedEvent) {
				t.Fatalf("Pump = %v, want ErrMalformedEvent", err)
			}
			if n := len(e.rt.Stops()); n != 1 {
				t.Errorf("Stops = %d", n)
			}
			stopped := byTarget(e.entries(t), "session-stopped")
			if len(stopped) != 1 || stopped[0].Attrs["reason"] != "malformed-event" {
				t.Errorf("session-stopped entries = %v", stopped)
			}
			if got := agentEntries(e.entries(t)); len(got) != 0 {
				t.Errorf("a malformed event was audited as %v", got)
			}
		})
	}
}

func TestSession_StreamErrorStopsSession(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	boom := errors.New("connection reset")
	emit(t, e.rt, s.ID(), ok(runtime.ToolCall, "git"))
	_ = e.rt.EmitErr(s.ID(), boom)
	if err := s.Pump(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("Pump = %v", err)
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 1 || stopped[0].Attrs["reason"] != "stream-error" || len(e.rt.Stops()) != 1 {
		t.Errorf("stopped = %v, stops = %v", stopped, e.rt.Stops())
	}
}

func TestSession_AuditFailureStopsSession(t *testing.T) { // AGT-6
	t.Parallel()
	// Appends: 1 admission, 2 started, 3 the first event (fails), 4 session-stopped.
	e := newEnv(t, envOpts{failAudit: 3})
	s := e.startCoder(t)
	emit(t, e.rt, s.ID(), ok(runtime.ToolCall, "git"), ok(runtime.ToolCall, "go"))
	err := s.Pump(t.Context())
	if !errors.Is(err, errAudit) {
		t.Fatalf("Pump = %v, want the audit error", err)
	}
	if len(e.rt.Stops()) != 1 {
		t.Errorf("Stops = %v", e.rt.Stops())
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 1 || stopped[0].Attrs["reason"] != "audit-failure" {
		t.Errorf("stopped = %v", stopped)
	}
	if got := agentEntries(e.entries(t)); len(got) != 0 {
		t.Errorf("agent entries = %v, want none", got)
	}
}

func TestSession_StopTimesOut(t *testing.T) { // RUN-2
	t.Parallel()
	// remaining is the time left on the stop context when the hook starts, in nanoseconds. The default fallback
	// is 5s, so a value of at most 1s proves the configured 1ms DetachTimeout set the deadline. It can be negative when
	// scheduling delays the hook past the deadline, so only the upper bound is checked. A missing deadline stores 1h.
	var remaining atomic.Int64
	rt := &fake.Runtime{StopHook: func(ctx context.Context) error {
		if dl, ok := ctx.Deadline(); ok {
			remaining.Store(int64(time.Until(dl)))
		} else {
			remaining.Store(int64(time.Hour))
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	// DetachTimeout bounds both the hanging stop and the session-stopped append that follows it. On a slow
	// scheduler the append can miss its own 1ms deadline, which made this test flaky. The wrapper decouples
	// them: the append always arrives after its deadline has passed (the worst case, made deterministic
	// without a sleep) and is then written with an uncancelled context.
	var stoppedWithDeadline, stoppedWithoutDeadline atomic.Bool
	wrap := func(next runtime.Auditor) runtime.Auditor {
		return auditorFunc(func(ctx context.Context, r audit.Record) (audit.Entry, error) {
			if r.Target != "session-stopped" {
				return next.Append(ctx, r)
			}
			if _, has := ctx.Deadline(); has {
				stoppedWithDeadline.Store(true)
				<-ctx.Done()
			} else {
				stoppedWithoutDeadline.Store(true)
			}
			return next.Append(context.WithoutCancel(ctx), r)
		})
	}
	e := newEnv(t, envOpts{rt: rt, detach: time.Millisecond, wrap: wrap})
	s := e.startCoder(t)
	emit(t, rt, s.ID(), runtime.Event{Kind: "bogus", Target: "t", Outcome: "ok"})
	done := make(chan error, 1)
	go func() { done <- s.Pump(t.Context()) }()
	select {
	case err := <-done:
		if !errors.Is(err, runtime.ErrMalformedEvent) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Pump = %v, want the malformed event joined with the stop deadline", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Pump hangs on a runtime that does not stop")
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 1 || stopped[0].Outcome != "error" || stopped[0].Attrs["reason"] != "malformed-event" {
		t.Errorf("stopped = %v", stopped)
	}
	if got := time.Duration(remaining.Load()); got > time.Second {
		t.Errorf("stop deadline had %v left at the hook, want at most 1s (DetachTimeout, not the 5s fallback)", got)
	}
	if !stoppedWithDeadline.Load() || stoppedWithoutDeadline.Load() {
		t.Errorf("session-stopped append had a deadline = %v, had none = %v; want bounded by DetachTimeout",
			stoppedWithDeadline.Load(), stoppedWithoutDeadline.Load())
	}
}

func TestSession_UntrustedTargetEscaped(t *testing.T) { // SEC-1
	t.Parallel()
	tests := map[string]struct {
		target  string
		changed bool
	}{
		"control characters": {"git\nseq=999 actor_id=\"root\"\x1b[31m", true},
		"invalid UTF-8":      {"git\xff\xfe", true},
		"bidi override":      {"cmd\u202eevil", true},
		"10 KiB":             {strings.Repeat("a", 10<<10), true},
		"plain ASCII":        {"git", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, envOpts{})
			s := e.startCoder(t)
			if err := s.Record(t.Context(), ok(runtime.ToolCall, tt.target)); err != nil {
				t.Fatal(err)
			}
			got := agentEntries(e.entries(t))
			if len(got) != 1 {
				t.Fatalf("entries = %v", got)
			}
			stored, digest := got[0].Target, got[0].Attrs["target_sha256"]
			if want := yamlsafe.Escape(tt.target, 256); stored != want {
				t.Errorf("stored target = %q, want %q", stored, want)
			}
			if len(stored) > 256 || !utf8.ValidString(stored) || strings.ContainsAny(stored, "\n\x1b\u202e") {
				t.Errorf("stored target %q is not safe", stored)
			}
			if tt.changed {
				sum := sha256.Sum256([]byte(tt.target))
				if digest != hex.EncodeToString(sum[:]) {
					t.Errorf("target_sha256 = %q", digest)
				}
			} else if _, has := got[0].Attrs["target_sha256"]; has || stored != tt.target {
				t.Errorf("a plain target was altered: %q %v", stored, got[0].Attrs)
			}
		})
	}
}

func TestSession_BindChange(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	head := e.head(t)
	if err := s.BindChange(t.Context(), changeSubject); err != nil {
		t.Fatal(err)
	}
	got := e.entriesAfter(t, head)
	if len(got) != 1 {
		t.Fatalf("entries = %v", got)
	}
	l := got[0]
	if l.Action != audit.ActionLink || l.Subject != changeSubject || l.Link == nil || *l.Link != issueSubject ||
		l.Target != "session-subject" || l.Outcome != "ok" || l.Actor != (audit.Actor{Kind: audit.ActorFactory, ID: identity}) ||
		l.TemplateVersion != buildVersion || l.Attrs["session"] != string(s.ID()) {
		t.Errorf("link entry = %v", l)
	}
	if s.Subject() != changeSubject {
		t.Errorf("Subject = %+v", s.Subject())
	}
	if err := s.BindChange(t.Context(), changeSubject); err != nil {
		t.Errorf("binding the same change again = %v", err)
	}
	if n := len(e.entriesAfter(t, head)); n != 1 {
		t.Errorf("the same change was linked %d times", n)
	}
	other := audit.Subject{Kind: audit.SubjectChange, Repo: "123456789", ID: "PR_kwDOAbCd13"}
	if err := s.BindChange(t.Context(), other); !errors.Is(err, runtime.ErrSubjectBound) {
		t.Errorf("binding another change = %v, want ErrSubjectBound", err)
	}
	if s.Subject() != changeSubject {
		t.Error("a refused bind changed the subject")
	}
}

func TestSession_BindChange_Refusals(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	head := e.head(t)
	for name, subj := range map[string]audit.Subject{
		"cross-repo": {Kind: audit.SubjectChange, Repo: "acme/other", ID: "PR_kwDOAbCd12"},
		"an issue":   {Kind: audit.SubjectIssue, Repo: "123456789", ID: "PR_kwDOAbCd12"},
		"install":    {Kind: audit.SubjectInstall, ID: "inst-1"},
		"bad id":     {Kind: audit.SubjectChange, Repo: "acme/widgets", ID: "7 7"},
		"empty":      {},
	} {
		if err := s.BindChange(t.Context(), subj); !errors.Is(err, runtime.ErrInvalidRequest) {
			t.Errorf("%s: BindChange = %v, want ErrInvalidRequest", name, err)
		}
	}
	if s.Subject() != issueSubject || len(e.entriesAfter(t, head)) != 0 {
		t.Error("a refused bind changed the subject or the log")
	}
}

func TestSession_BindChange_StartedOnChange(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s, err := e.launcher.Start(t.Context(), runtime.StartRequest{RequestID: "r", Role: "coder", Subject: changeSubject, Task: harnesstest.TaskPtr()})
	if err != nil {
		t.Fatal(err)
	}
	other := audit.Subject{Kind: audit.SubjectChange, Repo: "123456789", ID: "PR_kwDOAbCd13"}
	if err := s.BindChange(t.Context(), other); !errors.Is(err, runtime.ErrSubjectBound) {
		t.Errorf("BindChange = %v, want ErrSubjectBound", err)
	}
	if err := s.BindChange(t.Context(), changeSubject); err != nil {
		t.Errorf("same change = %v", err)
	}
}

func TestSession_BindChange_FailedLinkKeepsIssue(t *testing.T) { // AGT-6, NFR-4
	t.Parallel()
	// Appends: 1 admission, 2 started, 3 the link (fails).
	e := newEnv(t, envOpts{failAudit: 3})
	s := e.startCoder(t)
	if err := s.BindChange(t.Context(), changeSubject); !errors.Is(err, errAudit) {
		t.Fatalf("BindChange = %v", err)
	}
	if s.Subject() != issueSubject {
		t.Fatalf("Subject = %+v after a failed link", s.Subject())
	}
	if err := s.Record(t.Context(), ok(runtime.ToolCall, "git")); err != nil {
		t.Fatal(err)
	}
	if got := agentEntries(e.entries(t)); len(got) != 1 || got[0].Subject != issueSubject {
		t.Errorf("entries = %v", got)
	}
	if err := s.BindChange(t.Context(), changeSubject); err != nil {
		t.Errorf("a retry = %v", err)
	}
}

func TestSession_BindChange_ConcurrentWithPump(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	const n = 200
	for i := range n {
		emit(t, e.rt, s.ID(), ok(runtime.ToolCall, "call-"+strconv.Itoa(i)))
	}
	_ = e.rt.End(s.ID())
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := s.Pump(context.Background()); err != nil {
			t.Errorf("Pump: %v", err)
		}
	})
	wg.Go(func() {
		if err := s.BindChange(context.Background(), changeSubject); err != nil {
			t.Errorf("BindChange: %v", err)
		}
	})
	wg.Wait()
	es := e.entries(t)
	var linkSeq uint64
	for i := range es {
		if es[i].Action == audit.ActionLink {
			linkSeq = es[i].Seq
		}
	}
	if linkSeq == 0 {
		t.Fatal("no link entry")
	}
	agents := agentEntries(es)
	if len(agents) != n {
		t.Fatalf("agent entries = %d, want %d", len(agents), n)
	}
	for i := range agents {
		en := &agents[i]
		want := issueSubject
		if en.Seq > linkSeq {
			want = changeSubject
		}
		if en.Subject != want {
			t.Errorf("entry %d has subject %+v, want %+v", en.Seq, en.Subject, want)
		}
	}
}

func TestSession_StopIdempotent(t *testing.T) {
	t.Parallel()
	t.Run("concurrent double stop", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, envOpts{})
		s := e.startCoder(t)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if err := s.Stop(context.Background()); err != nil {
					t.Errorf("Stop: %v", err)
				}
			})
		}
		wg.Wait()
		if n := len(e.rt.Stops()); n != 1 {
			t.Errorf("Runtime.Stop calls = %d", n)
		}
		stopped := byTarget(e.entries(t), "session-stopped")
		if len(stopped) != 1 || stopped[0].Attrs["reason"] != "requested" || stopped[0].Outcome != "ok" {
			t.Errorf("stopped = %v", stopped)
		}
		// Events that were in flight can still be audited.
		if err := s.Record(t.Context(), ok(runtime.ToolCall, "late")); err != nil {
			t.Errorf("Record after Stop = %v", err)
		}
	})
	t.Run("fail-closed stop then Stop", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, envOpts{})
		s := e.startCoder(t)
		emit(t, e.rt, s.ID(), runtime.Event{Kind: "bogus", Target: "t", Outcome: "ok"})
		if err := s.Pump(t.Context()); !errors.Is(err, runtime.ErrMalformedEvent) {
			t.Fatalf("Pump = %v", err)
		}
		if err := s.Stop(t.Context()); err != nil {
			t.Errorf("Stop = %v", err)
		}
		if n := len(e.rt.Stops()); n != 1 {
			t.Errorf("Runtime.Stop calls = %d", n)
		}
		if n := len(byTarget(e.entries(t), "session-stopped")); n != 1 {
			t.Errorf("session-stopped entries = %d", n)
		}
	})
}

func TestSession_StopFailureRetryable(t *testing.T) { // RUN-2, NFR-4
	t.Parallel()
	boom := errors.New("kubelet gone")
	var calls atomic.Int32
	rt := &fake.Runtime{StopHook: func(context.Context) error {
		if calls.Add(1) == 1 {
			return boom
		}
		return nil
	}}
	e := newEnv(t, envOpts{rt: rt})
	s := e.startCoder(t)
	if err := s.Stop(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("first Stop = %v", err)
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatalf("second Stop = %v", err)
	}
	if n := len(e.rt.Stops()); n != 2 {
		t.Errorf("Runtime.Stop calls = %d, want 2", n)
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 2 || stopped[0].Outcome != "error" || stopped[1].Outcome != "ok" {
		t.Fatalf("stopped = %v", stopped)
	}
	if err := s.Stop(t.Context()); err != nil || len(e.rt.Stops()) != 2 || len(byTarget(e.entries(t), "session-stopped")) != 2 {
		t.Errorf("a stop after success called the runtime or appended again (err %v)", err)
	}
}

func TestSession_StopDetachesFromCaller(t *testing.T) { // RUN-2
	t.Parallel()
	var stopCtxErr error
	var hasDeadline bool
	rt := &fake.Runtime{StopHook: func(ctx context.Context) error {
		stopCtxErr = ctx.Err()
		_, hasDeadline = ctx.Deadline()
		return nil
	}}
	e := newEnv(t, envOpts{rt: rt})
	s := e.startCoder(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop with a cancelled ctx = %v", err)
	}
	if stopCtxErr != nil || !hasDeadline {
		t.Errorf("Runtime.Stop ctx: err = %v, deadline = %v; want live and bounded", stopCtxErr, hasDeadline)
	}
}

func TestSession_StopBoundedWithoutCallerDeadline(t *testing.T) { // RUN-2
	t.Parallel()
	rt := &fake.Runtime{StopHook: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	e := newEnv(t, envOpts{rt: rt, detach: 50 * time.Millisecond})
	s := e.startCoder(t)
	done := make(chan error, 1)
	go func() { done <- s.Stop(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Stop = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop hangs on a runtime that does not answer")
	}
}

func TestSession_ConcurrentStopsOneRuntimeStop(t *testing.T) { // RUN-2
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := s.Stop(context.Background()); err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
	}
	wg.Wait()
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1", n)
	}
	if n := len(byTarget(e.entries(t), "session-stopped")); n != 1 {
		t.Errorf("session-stopped entries = %d, want 1", n)
	}
}

func TestSession_StopOrderedWithBindChange(t *testing.T) { // AGT-6
	t.Parallel()
	for range 100 {
		e := newEnv(t, envOpts{wrap: func(next runtime.Auditor) runtime.Auditor {
			return auditorFunc(func(ctx context.Context, r audit.Record) (audit.Entry, error) {
				goruntime.Gosched()
				return next.Append(ctx, r)
			})
		}})
		s := e.startCoder(t)
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := s.BindChange(context.Background(), changeSubject); err != nil {
				t.Errorf("BindChange: %v", err)
			}
		})
		wg.Go(func() {
			if err := s.Stop(context.Background()); err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
		wg.Wait()
		es := e.entries(t)
		var linkSeq uint64
		for i := range es {
			if es[i].Action == audit.ActionLink {
				linkSeq = es[i].Seq
			}
		}
		stopped := byTarget(es, "session-stopped")
		if linkSeq == 0 || len(stopped) != 1 {
			t.Fatalf("link seq %d, stopped %v", linkSeq, stopped)
		}
		onChange := stopped[0].Subject == changeSubject
		if onChange != (linkSeq < stopped[0].Seq) {
			t.Fatalf("session-stopped (seq %d) has subject %+v, link at seq %d", stopped[0].Seq, stopped[0].Subject, linkSeq)
		}
	}
}

func stoppedReason(t *testing.T, e *env) string {
	t.Helper()
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 1 {
		t.Fatalf("session-stopped entries = %v", stopped)
	}
	return stopped[0].Attrs["reason"]
}

func TestSession_PumpCancelledWhileAppending(t *testing.T) { // RUN-2, AGT-6
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newEnv(t, envOpts{wrap: func(next runtime.Auditor) runtime.Auditor {
		return auditorFunc(func(actx context.Context, r audit.Record) (audit.Entry, error) {
			if r.Actor.Kind == audit.ActorAgent {
				cancel()
				return audit.Entry{}, actx.Err()
			}
			return next.Append(actx, r)
		})
	}})
	s := e.startCoder(t)
	emit(t, e.rt, s.ID(), ok(runtime.ToolCall, "git"))
	err := s.Pump(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Pump = %v, want context.Canceled", err)
	}
	if got := stoppedReason(t, e); got != "cancelled" {
		t.Errorf("reason = %q, want cancelled", got)
	}
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d", n)
	}
}

func TestSession_PumpCancelledStopsSession(t *testing.T) { // RUN-2, AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Pump(ctx) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Pump = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Pump ignores cancellation")
	}
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("a cancelled Pump stopped the session %d times, want 1", n)
	}
	if got := stoppedReason(t, e); got != "cancelled" {
		t.Errorf("reason = %q, want cancelled", got)
	}
}

func TestSession_PumpIsSingleUse(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	emit(t, e.rt, s.ID(), ok(runtime.ToolCall, "git"), ok(runtime.ToolCall, "go"))
	_ = e.rt.End(s.ID())
	if err := s.Pump(t.Context()); err != nil {
		t.Fatalf("first Pump = %v", err)
	}
	if err := s.Pump(t.Context()); !errors.Is(err, runtime.ErrPumpStarted) {
		t.Fatalf("second Pump = %v, want ErrPumpStarted", err)
	}
	if n := len(agentEntries(e.entries(t))); n != 2 {
		t.Errorf("agent entries = %d, want 2: a second Pump replayed events", n)
	}
	// Only the first Pump's end of stream stopped the session; the refused second Pump stopped nothing.
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1 (a refused Pump must not stop again)", n)
	}
}

func TestSession_PumpEOFStopsRunningSession(t *testing.T) { // AGT-6, RUN-2
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	emit(t, e.rt, s.ID(), ok(runtime.ToolCall, "git"))
	if err := e.rt.End(s.ID()); err != nil {
		t.Fatal(err)
	}
	if err := s.Pump(t.Context()); err != nil {
		t.Fatalf("Pump = %v", err)
	}
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1", n)
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 1 || stopped[0].Attrs["reason"] != "stream-ended" || stopped[0].Outcome != "ok" {
		t.Errorf("session-stopped entries = %v", stopped)
	}
}

func TestSession_PumpEOFAfterStopNoExtraEntry(t *testing.T) { // AGT-6
	t.Parallel()
	e := newEnv(t, envOpts{})
	s := e.startCoder(t)
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Pump(t.Context()); err != nil {
		t.Fatalf("Pump = %v", err)
	}
	if n := len(e.rt.Stops()); n != 1 {
		t.Errorf("Runtime.Stop calls = %d, want 1", n)
	}
	stopped := byTarget(e.entries(t), "session-stopped")
	if len(stopped) != 1 || stopped[0].Attrs["reason"] != "requested" {
		t.Errorf("session-stopped entries = %v", stopped)
	}
}

func TestSession_StopAuditFailureRetriesAppendOnly(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	var failed atomic.Bool
	e := newEnv(t, envOpts{wrap: func(inner runtime.Auditor) runtime.Auditor {
		return auditorFunc(func(ctx context.Context, r audit.Record) (audit.Entry, error) {
			if r.Target == "session-stopped" && failed.CompareAndSwap(false, true) {
				return audit.Entry{}, errAudit
			}
			return inner.Append(ctx, r)
		})
	}})
	s := e.startCoder(t)
	if err := s.Stop(t.Context()); !errors.Is(err, errAudit) {
		t.Fatalf("first Stop = %v, want the audit error", err)
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatalf("second Stop = %v", err)
	}
	check := func(when string) {
		t.Helper()
		if n := len(e.rt.Stops()); n != 1 {
			t.Errorf("%s: Runtime.Stop calls = %d, want 1", when, n)
		}
		stopped := byTarget(e.entries(t), "session-stopped")
		if len(stopped) != 1 || stopped[0].Outcome != "ok" || stopped[0].Attrs["reason"] != "requested" {
			t.Errorf("%s: session-stopped entries = %v", when, stopped)
		}
	}
	check("after the retry")
	if err := s.Stop(t.Context()); err != nil {
		t.Fatalf("third Stop = %v", err)
	}
	check("after a third Stop")
}

// malformedStream returns ErrMalformedEvent from Next.
type malformedStream struct{}

func (malformedStream) Next(context.Context) (runtime.Event, error) {
	return runtime.Event{}, runtime.ErrMalformedEvent
}
func (malformedStream) Close() error { return nil }

type malformedRuntime struct{ *fake.Runtime }

func (malformedRuntime) Events(context.Context, runtime.SessionID) (runtime.EventStream, error) {
	return malformedStream{}, nil
}

func TestSession_PumpMalformedBeatsCancelled(t *testing.T) { // AGT-6, SEC-1
	t.Parallel()
	rt := &fake.Runtime{}
	e := newEnv(t, envOpts{rt: rt})
	// Swap in a launcher whose runtime reports a malformed event.
	l, err := runtime.NewLauncher(runtime.Config{
		Templates: catalogtest.Source(t),
		Runtime:   malformedRuntime{rt}, Install: e.source, Qualifications: genuineStore(t, e.cfg),
		Audit: e.log, Identity: identity, BuildVersion: buildVersion, Harness: harnesstest.Sandbox(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := l.Start(t.Context(), coderRequest())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Pump(ctx); !errors.Is(err, runtime.ErrMalformedEvent) {
		t.Fatalf("Pump = %v, want ErrMalformedEvent", err)
	}
	if got := stoppedReason(t, e); got != "malformed-event" {
		t.Errorf("reason = %q, want malformed-event", got)
	}
}
