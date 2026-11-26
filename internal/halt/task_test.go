// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/store"
)

// notices are the factory's notice comments on the control issue, oldest first.
func (r *rig) notices() []forge.Comment {
	r.t.Helper()
	all, err := r.fg.ListComments(r.t.Context(), r.ctlRepo, r.ctl.Number)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []forge.Comment
	for i := range all {
		c := all[i]
		if c.Author.ID == r.fg.FactoryActor().ID && strings.HasPrefix(c.Body, "<!-- lightsout:halt ") {
			out = append(out, c)
		}
	}
	return out
}

func (r *rig) tick() {
	r.t.Helper()
	if err := r.svc.Task().Run(r.t.Context()); err != nil {
		r.t.Fatalf("Task: %v", err)
	}
}

// setNoticeComment points the state's notice at comment id, as if that were the one the factory posted.
func (r *rig) setNoticeComment(id string) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, row, err := halt.Load(ctx, tx, installID)
		if err != nil {
			return err
		}
		var p map[string]any
		if uerr := json.Unmarshal(row.Payload, &p); uerr != nil {
			return uerr
		}
		notice, ok := p["notice"].(map[string]any)
		if !ok {
			return errors.New("the payload has no notice")
		}
		notice["comment"] = id
		if row.Payload, err = json.Marshal(p); err != nil {
			return err
		}
		_, err = tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func TestTask_EnsureOnceAndNoticePerGeneration(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	s0, rev0 := r.state()
	if s0.Generation != 0 || s0.Halted || len(s0.Epoch) != 64 {
		t.Fatalf("Ensure created %+v", s0)
	}
	if err := r.svc.Ensure(t.Context()); err != nil { // idempotent: neither the epoch nor the generation moves
		t.Fatal(err)
	}
	if s, rev := r.state(); s.Epoch != s0.Epoch || rev != rev0 {
		t.Errorf("a second Ensure changed the state")
	}
	r.tick()
	r.tick()
	ns := r.notices()
	if len(ns) != 1 {
		t.Fatalf("%d notices after two ticks, want 1", len(ns))
	}
	want := "<!-- lightsout:halt " + rev0 + " -->\n"
	if !strings.HasPrefix(ns[0].Body, want) || !strings.Contains(ns[0].Body, "/lightsout halt "+rev0) || !strings.Contains(ns[0].Body, "running") {
		t.Errorf("notice body:\n%s", ns[0].Body)
	}
	if strings.HasPrefix(ns[0].Body, "/lightsout") || !strings.Contains(ns[0].Body, "\n") {
		t.Error("the notice could be read as a command")
	}
	r.command(r.adminA, "halt", rev0)
	r.tick()
	r.tick()
	ns = r.notices()
	if len(ns) != 2 {
		t.Fatalf("%d notices after a halt, want 2", len(ns))
	}
	rev1 := r.mustRevision(1)
	by := "fake:" + r.adminA.ID
	if !strings.Contains(ns[1].Body, "HALTED") || !strings.Contains(ns[1].Body, "/lightsout resume "+rev1) || !strings.Contains(ns[1].Body, by) {
		t.Errorf("halted notice:\n%s", ns[1].Body)
	}
	if strings.Contains(ns[1].Body, r.adminA.Login) {
		t.Errorf("the notice names the login:\n%s", ns[1].Body)
	}
}

func TestTask_RepostsDeletedEditedAndForeignNotice(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.tick()
	first := r.notices()
	if len(first) != 1 {
		t.Fatalf("%d notices", len(first))
	}
	// Deleted.
	if err := r.fg.DeleteComment(t.Context(), r.ctlRepo, first[0].ID); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	ns := r.notices()
	if len(ns) != 1 || ns[0].ID == first[0].ID {
		t.Fatalf("after a deletion the notices are %+v", ns)
	}
	// Edited, even to the same text.
	if err := r.fg.EditComment(t.Context(), r.ctlRepo, ns[0].ID, ns[0].Body); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	ns2 := r.notices()
	if len(ns2) != 2 || ns2[1].ID == ns[0].ID {
		t.Fatalf("after an edit the notices are %+v", ns2)
	}
	// Another author's comment with the right text, recorded as the notice.
	_, rev := r.state()
	foreign := r.sayOnControl(r.adminA, "<!-- lightsout:halt "+rev+" -->\n"+strings.SplitN(ns2[1].Body, "\n", 2)[1])
	r.setNoticeComment(foreign.ID)
	before := len(r.notices())
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	if got := len(r.notices()); got != before+1 {
		t.Fatalf("a notice by another author was trusted: %d notices, want %d", got, before+1)
	}
	before = len(r.notices())
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	if got := len(r.notices()); got != before {
		t.Errorf("an intact notice was posted again")
	}
}

// noticeCheckEvery is the default of Config.NoticeCheckEvery, which the rig does not override.
const noticeCheckEvery = 5 * time.Minute

func TestTask_NoticeCheckIsRateLimited(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.tick() // posts the notice
	g0, p0 := r.spy.calls()
	for range 50 {
		r.clock.Advance(noticeCheckEvery / 100)
		r.tick()
	}
	if g, p := r.spy.calls(); g != g0 || p != p0 {
		t.Fatalf("within NoticeCheckEvery: %d GetComment and %d posts more, want none", g-g0, p-p0)
	}
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	if g, p := r.spy.calls(); g != g0+1 || p != p0 {
		t.Fatalf("after NoticeCheckEvery: %d GetComment and %d posts more, want exactly one read", g-g0, p-p0)
	}
	r.tick() // the check just ran: the next one is a full interval away
	if g, _ := r.spy.calls(); g != g0+1 {
		t.Errorf("a second check ran at once: %d GetComment calls", g-g0)
	}
}

func TestTask_StateChangePostsWithoutForgeRead(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.tick()
	g0, _ := r.spy.calls()
	r.command(r.adminA, "halt", r.mustRevision(0))
	r.tick() // the very next tick, well within NoticeCheckEvery
	if g, _ := r.spy.calls(); g != g0 {
		t.Errorf("%d GetComment calls to post the notice of a new state, want none", g-g0)
	}
	if n := len(r.notices()); n != 2 {
		t.Errorf("%d notices after a halt, want 2", n)
	}
}

func TestTask_FailedPostIsRetried(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	boom := errors.New("secret-internal-text")
	r.spy.set(func(s *forgeSpy) { s.postErr = boom })
	r.tick()
	r.tick()
	if n := len(r.notices()); n != 0 {
		t.Fatalf("%d notices although every post failed", n)
	}
	if s, _ := r.state(); s.Notice.Revision != "" {
		t.Errorf("a failed post was recorded: %+v", s.Notice)
	}
	logs := r.logs.String()
	if !strings.Contains(logs, "halt_notice_post_failed") || strings.Contains(logs, "secret-internal-text") {
		t.Errorf("log:\n%s", logs)
	}
	r.spy.set(func(s *forgeSpy) { s.postErr = nil })
	r.tick()
	if n := len(r.notices()); n != 1 {
		t.Fatalf("%d notices after the forge recovered, want 1", n)
	}
}

func TestTask_UnreadableNoticeIsNotPostedAgain(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.tick()
	r.spy.set(func(s *forgeSpy) { s.getErr = errors.New("forge down") })
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	if n := len(r.notices()); n != 1 {
		t.Fatalf("%d notices while the forge could not be read, want 1", n)
	}
	if !strings.Contains(r.logs.String(), "halt_notice_read_failed") {
		t.Errorf("the failed read was not logged:\n%s", r.logs)
	}
}

func TestTask_NoControlIssueConfigured(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.src.set(installConfigNoHalt(t, []string{r.adminA.ID}), nil)
	r.tick()
	if n := len(r.notices()); n != 0 {
		t.Errorf("%d notices without a control issue", n)
	}
	if g, p := r.spy.calls(); g != 0 || p != 0 {
		t.Errorf("forge calls without a control issue: %d gets, %d posts", g, p)
	}
	if !strings.Contains(r.logs.String(), "halt_no_control_issue") {
		t.Errorf("no halt_no_control_issue in the log:\n%s", r.logs)
	}
}

func TestTask_StateMovesWhilePosting(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.tick() // notice of generation 0
	r.command(r.adminA, "halt", r.mustRevision(0))
	// The tick reads generation 1 and posts its notice; a resume lands before the notice is recorded, so the record
	// (a compare-and-swap on the version and revision it read) conflicts and is not written.
	r.spy.set(func(s *forgeSpy) {
		s.afterPost = func() {
			s.mu.Lock()
			s.afterPost = nil
			s.mu.Unlock()
			r.command(r.adminA, "resume", r.mustRevision(1))
		}
	})
	r.tick()
	if s, _ := r.state(); s.Generation != 2 || s.Notice.Revision != r.mustRevision(0) {
		t.Fatalf("state = generation %d, notice %s: the stale notice was recorded", s.Generation, s.Notice.Revision)
	}
	r.tick() // the next tick posts the notice of the state that is current now
	s, rev := r.state()
	if s.Notice.Revision != rev {
		t.Errorf("notice revision %s, want %s", s.Notice.Revision, rev)
	}
	if n := len(r.notices()); n != 3 { // generation 0, the orphan of generation 1, generation 2
		t.Errorf("%d notices, want 3", n)
	}
}

func TestFenceTask_FencesOnlyWhileHalted(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	ft := r.svc.FenceTask()
	if ft.Name != "halt-fence" || ft.Every != 2*time.Second {
		t.Errorf("task = %q every %v", ft.Name, ft.Every)
	}
	if err := ft.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := r.fence.count(); n != 0 {
		t.Fatalf("fenced %d times while running", n)
	}
	r.command(r.adminA, "halt", r.mustRevision(0))
	g0, p0 := r.spy.calls()
	for range 3 {
		if err := ft.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.fence.count(); n != 3 {
		t.Fatalf("fenced %d times in 3 ticks while halted, want 3", n)
	}
	if g, p := r.spy.calls(); g != g0 || p != p0 {
		t.Errorf("the fence task made forge calls (%d gets, %d posts)", g-g0, p-p0)
	}
	// A failing fencer is logged by type and tried again.
	r.fence.err = errors.New("secret-internal-text")
	if err := ft.Run(t.Context()); err != nil {
		t.Fatalf("a fencer failure was returned: %v", err)
	}
	if logs := r.logs.String(); !strings.Contains(logs, "halt_fence_failed") || strings.Contains(logs, "secret-internal-text") {
		t.Errorf("log:\n%s", logs)
	}
	r.command(r.adminA, "resume", r.mustRevision(1))
	before := r.fence.count()
	if err := ft.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.fence.count() != before {
		t.Error("fenced after the resume")
	}
}

func TestFenceTask_IndependentOfSlowForge(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.tick() // the notice exists, so the next tick reads it back
	r.command(r.adminA, "halt", r.mustRevision(0))
	r.tick() // the notice of generation 1
	block, entered := make(chan struct{}), make(chan struct{}, 1)
	r.spy.set(func(s *forgeSpy) { s.block, s.entered = block, entered })
	r.clock.Advance(noticeCheckEvery) // the notice check is due
	done := make(chan error, 1)
	go func() { done <- r.svc.Task().Run(t.Context()) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the notice task never reached the forge")
	}
	before := r.fence.count()
	for range 3 {
		fenced := make(chan error, 1)
		go func() { fenced <- r.svc.FenceTask().Run(t.Context()) }()
		select {
		case err := <-fenced:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the fence task waited for the slow forge")
		}
	}
	if got := r.fence.count() - before; got != 3 {
		t.Errorf("fenced %d times while the forge hung, want 3", got)
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTask_ControlIssueMovedPostsFreshNotice(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	r.tick()
	first := r.notices()
	if len(first) != 1 {
		t.Fatalf("%d notices", len(first))
	}
	moved, err := r.fg.AddIssue(t.Context(), r.ctlRepo, r.nobody, "new control", "body")
	if err != nil {
		t.Fatal(err)
	}
	r.src.set(installConfig(t, installRev1, []string{r.adminA.ID, r.adminB.ID}, string(r.ctlRepo), moved.Number), nil)
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	onNew, err := r.fg.ListComments(t.Context(), r.ctlRepo, moved.Number)
	if err != nil {
		t.Fatal(err)
	}
	var fresh []forge.Comment
	for _, c := range onNew {
		if c.Author.ID == r.fg.FactoryActor().ID && strings.HasPrefix(c.Body, "<!-- lightsout:halt ") {
			fresh = append(fresh, c)
		}
	}
	if len(fresh) != 1 {
		t.Fatalf("%d notices on the new control issue, want 1", len(fresh))
	}
	s, _ := r.state()
	if s.Notice.Comment != fresh[0].ID {
		t.Errorf("recorded notice %q, want the new one %q", s.Notice.Comment, fresh[0].ID)
	}
	before := len(r.notices())
	r.clock.Advance(noticeCheckEvery)
	r.tick()
	if got := len(r.notices()); got != before {
		t.Errorf("an intact notice on the new issue was posted again (%d notices, was %d)", got, before)
	}
}

func TestTask_WrongConfigPostsNothing(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	cases := map[string]*install.Config{
		"nil config":      nil,
		"another install": installConfigFor(t, "other-inst", installRev1, []string{r.adminA.ID}, string(r.ctlRepo), r.ctl.Number),
	}
	for name, cfg := range cases {
		r.src.set(cfg, nil)
		if err := r.svc.Task().Run(t.Context()); err == nil {
			t.Errorf("%s: Task returned nil, want an error", name)
		}
		if g, p := r.spy.calls(); g != 0 || p != 0 {
			t.Errorf("%s: forge calls (%d gets, %d posts), want none", name, g, p)
		}
		if n := len(r.notices()); n != 0 {
			t.Errorf("%s: %d notices posted", name, n)
		}
	}
}

// failingStore fails every transaction with err.
type failingStore struct {
	store.Store
	err error
}

func (f failingStore) Tx(context.Context, func(context.Context, store.Txn) error) error { return f.err }

// fenceServiceOn is a service whose gate reads from st and whose only fencer is fn.
func (r *rig) fenceServiceOn(st store.Store, fn halt.Fencer) *halt.Service {
	r.t.Helper()
	now := func() time.Time { return r.clock.Now().UTC() }
	denials, err := audit.New(r.st.Denials(), now)
	if err != nil {
		r.t.Fatal(err)
	}
	svc, err := halt.New(halt.Deps{
		Gate: halt.NewGate(st, installID), Store: r.st, Install: r.src, Denials: denials, Comments: r.spy, Poster: r.spy,
		Fencers: []halt.Fencer{fn}, Now: now, Rand: rand.NewChaCha8([32]byte{9}), Logger: slog.New(slog.DiscardHandler),
	}, halt.Config{InstallID: installID, Forge: fake.ForgeName, FactoryActorID: r.fg.FactoryActor().ID})
	if err != nil {
		r.t.Fatal(err)
	}
	return svc
}

func TestFenceTask_CorruptStateFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, row, err := halt.Load(ctx, tx, installID)
		if err != nil {
			return err
		}
		row.Payload = []byte(`{"v":1}`)
		_, err = tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = r.svc.FenceTask().Run(t.Context())
	if !errors.Is(err, halt.ErrState) {
		t.Fatalf("FenceTask = %v, want ErrState", err)
	}
	if n := r.fence.count(); n != 1 {
		t.Errorf("fenced %d times on a corrupt row, want 1", n)
	}
}

func TestFenceTask_MissingStateFailsClosed(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	empty := memStore(t, newClockFunc())
	f := &fencer{}
	err := r.fenceServiceOn(empty, f).FenceTask().Run(t.Context())
	if !errors.Is(err, halt.ErrNoState) {
		t.Fatalf("FenceTask = %v, want ErrNoState", err)
	}
	if f.count() != 1 {
		t.Errorf("fenced %d times with no row, want 1", f.count())
	}
}

func TestFenceTask_TransientErrorDoesNotFence(t *testing.T) { // SEC-6
	t.Parallel()
	r := newRig(t, memStore)
	boom := errors.New("store unreachable")
	f := &fencer{}
	err := r.fenceServiceOn(failingStore{Store: r.st, err: boom}, f).FenceTask().Run(t.Context())
	if !errors.Is(err, boom) {
		t.Fatalf("FenceTask = %v, want the read error", err)
	}
	if f.count() != 0 {
		t.Errorf("fenced %d times on a transient error, want 0", f.count())
	}
}
