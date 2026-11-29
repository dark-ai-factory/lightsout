// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

const secretToken = "ghs_tok-secret-123"

func denyProtected(p string) bool { return p == "CODEOWNERS" || strings.HasPrefix(p, "protected/") }

type pushRig struct {
	t    *testing.T
	gs   *gitServer
	c    *github.Client
	base string
	tok  *invalidatingToken
}

func newPushRig(t *testing.T, opts ...func(*github.Config)) *pushRig {
	t.Helper()
	gs := newGitServer(t)
	base := gs.seed("", "base", map[string]gf{
		"README":     {Data: "hello"},
		"src/a.txt":  {Data: "a"},
		"script.sh":  {Data: "#!/bin/sh"},
		"CODEOWNERS": {Data: "* @alice"},
		"link":       {Data: "README", Mode: modeLink},
	})
	gs.setRef("refs/heads/main", base)
	tok := &invalidatingToken{value: secretToken}
	cfg := github.Config{
		BaseURL: gs.srv.URL + "/", Tokens: tok, Clock: func() time.Time { return testNow }, MaxBodyBytes: 64 << 10,
	}
	for _, o := range opts {
		o(&cfg)
	}
	c, err := github.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &pushRig{t: t, gs: gs, c: c, base: base, tok: tok}
}

func (r *pushRig) bind(id string, mod ...func(*github.PushBinding)) (*github.Pusher, error) {
	b := github.PushBinding{
		Repo: forge.RepoID(repoID), Ref: "refs/heads/factory/" + id, TrustedBase: r.base,
		Policy: forge.PushPolicy{Deny: denyProtected}, Authorize: func(context.Context) error { return nil },
	}
	for _, m := range mod {
		m(&b)
	}
	return r.c.Pusher(r.t.Context(), b)
}

func (r *pushRig) pusher(id string, mod ...func(*github.PushBinding)) *github.Pusher {
	r.t.Helper()
	p, err := r.bind(id, mod...)
	if err != nil {
		r.t.Fatal(err)
	}
	return p
}

func write(path, data string) forge.Change {
	return forge.Change{Message: "m", Writes: []forge.FileWrite{{Path: path, Data: []byte(data)}}}
}

// refused requires a definitive refusal of the given sentinel.
func refused(t *testing.T, err, sentinel error) {
	t.Helper()
	if !errors.Is(err, sentinel) || !forge.IsPushRefusal(err) {
		t.Fatalf("error = %v, want a push refusal of %v", err, sentinel)
	}
}

func (r *pushRig) noEffect(name, ref string) {
	r.t.Helper()
	if n := r.gs.posts(); n != 0 {
		r.t.Errorf("%s: %d POST requests, want none", name, n)
	}
	if sha, ok := r.gs.ref(ref); ok {
		r.t.Errorf("%s: the ref exists at %s", name, sha)
	}
}

type raceResult struct {
	sha string
	err error
}

func race(ps []*github.Pusher, parent string, changes []forge.Change) []raceResult {
	out := make([]raceResult, len(ps))
	var wg sync.WaitGroup
	for i := range ps {
		wg.Go(func() {
			out[i].sha, out[i].err = ps[i].Push(context.Background(), parent, changes[i])
		})
	}
	wg.Wait()
	return out
}

func distinctChanges(n int) []forge.Change {
	out := make([]forge.Change, n)
	for i := range out {
		out[i] = write("f"+string(rune('a'+i))+".txt", "x")
	}
	return out
}

func sameChanges(n int) []forge.Change {
	out := make([]forge.Change, n)
	for i := range out {
		out[i] = write("same.txt", "x")
	}
	return out
}

// requireOneWinner checks exactly one success and a refused ErrConflict for every other racer.
func requireOneWinner(t *testing.T, res []raceResult) string {
	t.Helper()
	winner, wins := "", 0
	for _, r := range res {
		if r.err == nil {
			wins++
			winner = r.sha
			continue
		}
		refused(t, r.err, forge.ErrConflict)
	}
	if wins != 1 {
		t.Fatalf("%d pushes succeeded, want exactly 1", wins)
	}
	return winner
}

func TestPusher_ConcurrentPushesOneWins_FirstCreation(t *testing.T) { // SEC-2, INTG-1
	t.Parallel()
	for _, n := range []int{2, 8} {
		rig := newPushRig(t)
		ps := make([]*github.Pusher, n)
		for i := range ps {
			ps[i] = rig.pusher("race")
		}
		rig.gs.holdPreReads(n)
		winner := requireOneWinner(t, race(ps, rig.base, distinctChanges(n)))
		if got, _ := rig.gs.ref("refs/heads/factory/race"); got != winner {
			t.Fatalf("n=%d: ref = %s, want the winner %s", n, got, winner)
		}
		muts := rig.gs.mutations()
		if len(muts) != n {
			t.Fatalf("n=%d: %d mutations", n, len(muts))
		}
		for _, m := range muts {
			if m.Before != zeroOID {
				t.Errorf("n=%d: first creation sent beforeOid %s", n, m.Before)
			}
		}
		if rig.gs.transitionCount() != 1 {
			t.Errorf("n=%d: %d ref transitions", n, rig.gs.transitionCount())
		}
	}
}

func TestPusher_ConcurrentPushesOneWins_Update(t *testing.T) { // SEC-2, INTG-1
	t.Parallel()
	rig := newPushRig(t)
	first, err := rig.pusher("race").Push(t.Context(), rig.base, write("first.txt", "1"))
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	ps := make([]*github.Pusher, n)
	for i := range ps {
		ps[i] = rig.pusher("race")
	}
	rig.gs.holdPreReads(n)
	winner := requireOneWinner(t, race(ps, first, distinctChanges(n)))
	if got, _ := rig.gs.ref("refs/heads/factory/race"); got != winner {
		t.Fatalf("ref = %s, want the winner %s", got, winner)
	}
	for _, m := range rig.gs.mutations()[1:] {
		if m.Before != first {
			t.Errorf("update sent beforeOid %s, want the parent %s", m.Before, first)
		}
	}
}

func TestPusher_IdenticalCommitRace(t *testing.T) { // SEC-2, COST-3
	t.Parallel()
	for _, update := range []bool{false, true} {
		rig := newPushRig(t)
		parent := rig.base
		if update {
			var err error
			if parent, err = rig.pusher("same").Push(t.Context(), rig.base, write("first.txt", "1")); err != nil {
				t.Fatal(err)
			}
		}
		const n = 8
		ps := make([]*github.Pusher, n)
		for i := range ps {
			ps[i] = rig.pusher("same")
		}
		before := rig.gs.transitionCount()
		rig.gs.holdPreReads(n)
		res := race(ps, parent, sameChanges(n))
		winner := requireOneWinner(t, res)
		if got := rig.gs.transitionCount() - before; got != 1 {
			t.Fatalf("update=%v: %d ref transitions, want 1", update, got)
		}
		for _, m := range rig.gs.mutations()[before:] {
			if m.After != winner {
				t.Fatalf("update=%v: racers did not push the identical commit: %s vs %s", update, m.After, winner)
			}
		}
	}
}

func TestPusher_ExecutableModeSurvivesReadback(t *testing.T) { // INTG-1
	t.Parallel()
	rig := newPushRig(t)
	p := rig.pusher("exec")
	sha, err := p.Push(t.Context(), rig.base, forge.Change{Message: "exec", Writes: []forge.FileWrite{
		{Path: "bin/run.sh", Data: []byte("#!/bin/sh\n"), Executable: true},
		{Path: "script.sh", Data: []byte("#!/bin/sh"), Executable: true}, // a mode-only flip of a 0644 file
	}})
	if err != nil {
		t.Fatal(err)
	}
	tree, err := rig.c.Tree(t.Context(), forge.RepoID(repoID), sha)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bin/run.sh", "script.sh"} {
		fi, err := fs.Stat(tree, name)
		if err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: mode = %v, %v, want 0755", name, fi, err)
		}
	}
	bodies := rig.gs.postBodies("/git/trees")
	if len(bodies) != 1 || strings.Count(bodies[0], `"mode":"100755"`) != 2 {
		t.Fatalf("trees POST = %v, want two 100755 entries", bodies)
	}
}

func TestPusher_DroppedExecutableBitRefused(t *testing.T) { // INTG-1
	t.Parallel()
	rig := newPushRig(t)
	rig.gs.setFaults(gitFaults{StoreNonExec: true})
	_, err := rig.pusher("exec").Push(t.Context(), rig.base, forge.Change{Message: "exec", Writes: []forge.FileWrite{{Path: "bin/run.sh", Data: []byte("x"), Executable: true}}})
	if !errors.Is(err, forge.ErrIncomplete) || forge.IsPushRefusal(err) {
		t.Fatalf("error = %v, want ErrIncomplete", err)
	}
	if !strings.Contains(err.Error(), "bin/run.sh") {
		t.Errorf("error does not name the path: %v", err)
	}
	if n := len(rig.gs.mutations()); n != 0 {
		t.Fatalf("%d updateRefs requests, want none", n)
	}
	if _, ok := rig.gs.ref("refs/heads/factory/exec"); ok {
		t.Fatal("the ref was created")
	}
}

func TestPusher_BadObjectAnswersRefused(t *testing.T) { // SEC-1
	t.Parallel()
	for name, f := range map[string]gitFaults{
		"ReadbackExtraFile": {ExtraFile: true},
		"WrongBlobID":       {WrongBlobSHA: true},
		"TwoParentCommit":   {TwoParents: true},
		"ZeroCommitOID":     {ZeroCommit: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newPushRig(t)
			rig.gs.setFaults(f)
			_, err := rig.pusher("bad").Push(t.Context(), rig.base, write("new.txt", "n"))
			if !errors.Is(err, forge.ErrIncomplete) || forge.IsPushRefusal(err) {
				t.Fatalf("error = %v, want ErrIncomplete", err)
			}
			if n := len(rig.gs.mutations()); n != 0 {
				t.Fatalf("%d updateRefs requests, want none", n)
			}
			if _, ok := rig.gs.ref("refs/heads/factory/bad"); ok {
				t.Fatal("the ref was created")
			}
		})
	}
}

func TestPusher_RewoundHeadConflicts(t *testing.T) { // SEC-2
	t.Parallel()
	rig := newPushRig(t)
	c1 := rig.gs.seedOn(rig.base, "c1", map[string]*gf{"one": {Data: "1"}})
	c2 := rig.gs.seedOn(c1, "c2", map[string]*gf{"two": {Data: "2"}})
	rig.gs.setRef("refs/heads/factory/rew", c1)
	_, err := rig.pusher("rew").Push(t.Context(), c2, write("x", "x"))
	refused(t, err, forge.ErrConflict)
	if n := rig.gs.posts(); n != 0 {
		t.Fatalf("%d POSTs, want none", n)
	}
	if got, _ := rig.gs.ref("refs/heads/factory/rew"); got != c1 {
		t.Fatalf("ref moved to %s", got)
	}
}

func TestPusher_StaleParentConflicts(t *testing.T) { // SEC-2
	t.Parallel()
	rig := newPushRig(t)
	p := rig.pusher("stale")
	first, err := p.Push(t.Context(), rig.base, write("a", "1"))
	if err != nil {
		t.Fatal(err)
	}
	before := rig.gs.posts()
	_, err = p.Push(t.Context(), rig.base, write("b", "2"))
	refused(t, err, forge.ErrConflict)
	if rig.gs.posts() != before {
		t.Error("a stale parent caused a POST")
	}
	if got, _ := rig.gs.ref("refs/heads/factory/stale"); got != first {
		t.Fatalf("ref = %s, want %s", got, first)
	}
}

func TestPusher_AppliesWritesAndDeletes(t *testing.T) { // INTG-1
	t.Parallel()
	rig := newPushRig(t)
	sha, err := rig.pusher("apply").Push(t.Context(), rig.base, forge.Change{
		Message: "apply",
		Writes:  []forge.FileWrite{{Path: "a/b/c/new.txt", Data: []byte("deep")}, {Path: "docs/x.md", Data: []byte("# x")}, {Path: "README", Data: []byte("hello2")}},
		Deletes: []string{"src/a.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"a/b/c/new.txt": "deep", "docs/x.md": "# x", "README": "hello2", "script.sh": "#!/bin/sh"} {
		got, err := rig.c.ReadFile(t.Context(), forge.RepoID(repoID), sha, path)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", path, got, err, want)
		}
	}
	if _, err := rig.c.ReadFile(t.Context(), forge.RepoID(repoID), sha, "src/a.txt"); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("deleted file: %v", err)
	}
	var tree map[string]string
	files := rig.gs.files(sha)
	tree = map[string]string{}
	for p, f := range files {
		tree[p] = f.Mode
	}
	want := map[string]string{"a/b/c/new.txt": modeFile, "docs/x.md": modeFile, "README": modeFile, "script.sh": modeFile, "CODEOWNERS": modeFile, "link": modeLink}
	if diff := cmp.Diff(want, tree); diff != "" {
		t.Errorf("stored tree (-want +got):\n%s", diff)
	}
}

func TestPusher_TrustedBase(t *testing.T) { // SEC-1, SEC-3
	t.Parallel()
	rig := newPushRig(t)
	orphan := rig.gs.seed("", "orphan", map[string]gf{"README": {Data: "o"}})
	wf := rig.gs.seedOn(rig.base, "workflow", map[string]*gf{".github/workflows/x.yml": {Data: "on: push"}})
	owners := rig.gs.seedOn(rig.base, "owners", map[string]*gf{"CODEOWNERS": {Data: "* @mallory"}})
	for name, parent := range map[string]string{"orphan": orphan, "workflow": wf, "owners": owners} {
		_, err := rig.pusher("from-"+name).Push(t.Context(), parent, write("unrelated.txt", "u"))
		refused(t, err, forge.ErrForbidden)
		if _, ok := rig.gs.ref("refs/heads/factory/from-" + name); ok {
			t.Errorf("%s: the ref was created", name)
		}
	}
	if n := len(rig.gs.mutations()); n != 0 {
		t.Errorf("%d updateRefs requests, want none", n)
	}
}

func TestPusher_PolicyRefusals(t *testing.T) { // SEC-3
	t.Parallel()
	rig := newPushRig(t)
	p := rig.pusher("pol")
	for name, c := range map[string]forge.Change{
		"workflow":          write(".github/workflows/x.yml", "on: push"),
		"workflow case":     write(".GitHub/Workflows/x.yml", "on: push"),
		"workflow 8.3":      write("github~1/workfl~1/x.yml", "on: push"),
		"workflow trailing": write(".github./workflows /x.yml", "on: push"),
		"deny":              write("CODEOWNERS", "* @mallory"),
		"deny prefix":       write("protected/x", "x"),
		"deny delete":       {Message: "d", Deletes: []string{"CODEOWNERS"}},
		"rename":            {Message: "r", Deletes: []string{"CODEOWNERS"}, Writes: []forge.FileWrite{{Path: "docs/owners", Data: []byte("* @alice")}}},
		"mode only":         {Message: "m", Writes: []forge.FileWrite{{Path: "CODEOWNERS", Data: []byte("* @alice"), Executable: true}}},
	} {
		_, err := p.Push(t.Context(), rig.base, c)
		if !errors.Is(err, forge.ErrForbidden) || !forge.IsPushRefusal(err) {
			t.Errorf("%s: error = %v, want a refused ErrForbidden", name, err)
		}
	}
	rig.noEffect("policy", "refs/heads/factory/pol")
}

func TestPusher_InputRefusals(t *testing.T) { // SEC-1
	t.Parallel()
	type tc struct {
		name   string
		parent string
		change forge.Change
		want   error
	}
	var tests []tc
	for _, bad := range []string{
		".git/config", "a/.GIT/hooks/x", ".Git", "sub/.git", ".git ", ".git.", ".git...", ".git. .", "GIT~1/config", "git~1", "Git~1 ",
		"a/GIT~1./x", ".g\u200cit/config", ".git\u200d", "\xef\xbb\xbf.git/config", ".gi\u202at", ".\u206agit", ".git::$INDEX_ALLOCATION/x",
	} {
		tests = append(tests, tc{"git " + bad, "", write(bad, "x"), forge.ErrForbidden})
	}
	tests = append(tests,
		tc{"empty", "", forge.Change{Message: "empty"}, forge.ErrInvalid},
		tc{"duplicate", "", forge.Change{Writes: []forge.FileWrite{{Path: "a"}, {Path: "a"}}}, forge.ErrInvalid},
		tc{"delete missing", "", forge.Change{Deletes: []string{"missing.txt"}}, forge.ErrInvalid},
		tc{"below symlink", "", write("link/x.txt", "x"), forge.ErrSymlink},
		tc{"below file", "", write("README/x", "x"), forge.ErrInvalid},
		tc{"malformed parent", "abc123", write("a", "a"), forge.ErrNotFound},
		tc{"zero parent", zeroOID, write("a", "a"), forge.ErrNotFound},
		tc{"unknown parent", strings.Repeat("7", 40), write("a", "a"), forge.ErrNotFound},
	)
	for _, tt := range tests {
		rig := newPushRig(t)
		parent := tt.parent
		if parent == "" {
			parent = rig.base
		}
		_, err := rig.pusher("in").Push(t.Context(), parent, tt.change)
		if !errors.Is(err, tt.want) || !forge.IsPushRefusal(err) {
			t.Errorf("%s: error = %v, want a refused %v", tt.name, err, tt.want)
		}
		rig.noEffect(tt.name, "refs/heads/factory/in")
	}
}

func TestPusher_OverLimitFileRefused(t *testing.T) { // SEC-1
	t.Parallel()
	rig := newPushRig(t, func(c *github.Config) { c.TreeLimits = gittree.Limits{MaxFileBytes: 16} })
	_, err := rig.pusher("big").Push(t.Context(), rig.base, write("big.bin", strings.Repeat("x", 64)))
	refused(t, err, forge.ErrTooLarge)
	rig.noEffect("over limit", "refs/heads/factory/big")
}

func TestPusher_BindRefusals(t *testing.T) { // SEC-2, SEC-3
	t.Parallel()
	rig := newPushRig(t)
	type tc struct {
		name string
		mod  func(*github.PushBinding)
		want error
	}
	ref := func(r string) func(*github.PushBinding) { return func(b *github.PushBinding) { b.Ref = r } }
	tests := []tc{
		{"nil Deny", func(b *github.PushBinding) { b.Policy.Deny = nil }, forge.ErrInvalid},
		{"nil Authorize", func(b *github.PushBinding) { b.Authorize = nil }, forge.ErrInvalid},
		{"workflows", func(b *github.PushBinding) { b.Policy.Workflows = true }, forge.ErrUnsupported},
		{"main", ref("refs/heads/main"), forge.ErrForbidden},
		{"bare prefix", ref("refs/heads/factory/"), forge.ErrForbidden},
		{"tag", ref("refs/tags/factory/x"), forge.ErrForbidden},
		{"short ref", ref("factory/x"), forge.ErrForbidden},
		{"dot dot", ref("refs/heads/factory/a..b"), forge.ErrForbidden},
		{"lock", ref("refs/heads/factory/x.lock"), forge.ErrForbidden},
		{"long", ref("refs/heads/factory/" + strings.Repeat("a", 101)), forge.ErrForbidden},
		{"missing base", func(b *github.PushBinding) { b.TrustedBase = strings.Repeat("7", 40) }, forge.ErrInvalid},
		{"zero base", func(b *github.PushBinding) { b.TrustedBase = zeroOID }, forge.ErrInvalid},
		{"short base", func(b *github.PushBinding) { b.TrustedBase = "abc" }, forge.ErrInvalid},
		{"authorize fails", func(b *github.PushBinding) {
			b.Authorize = func(context.Context) error { return errors.New("revoked") }
		}, forge.ErrForbidden},
	}
	for _, tt := range tests {
		_, err := rig.bind("ok", tt.mod)
		if !errors.Is(err, tt.want) || !forge.IsPushRefusal(err) {
			t.Errorf("%s: error = %v, want %v", tt.name, err, tt.want)
		}
	}
	rig.gs.mu.Lock()
	rig.gs.defaultBranch = "factory/x"
	rig.gs.mu.Unlock()
	_, err := rig.bind("x")
	refused(t, err, forge.ErrForbidden)
	if n := rig.gs.posts(); n != 0 {
		t.Errorf("binding sent %d POSTs", n)
	}
}

func TestPusher_ProtectedFactoryRef(t *testing.T) { // SEC-2
	t.Parallel()
	rig := newPushRig(t)
	rig.gs.setRef("refs/heads/factory/locked", rig.base)
	rig.gs.protect("factory/locked")
	_, err := rig.pusher("locked").Push(t.Context(), rig.base, write("a", "1"))
	refused(t, err, forge.ErrForbidden)
	if n := rig.gs.posts(); n != 0 {
		t.Fatalf("%d POSTs, want none", n)
	}
	// A ruleset refuses the update itself, and the ref is where it was.
	rig.gs.setRef("refs/heads/factory/ruled", rig.base)
	rig.gs.setScript(mutReply{Kind: mutUnprocessable})
	_, err = rig.pusher("ruled").Push(t.Context(), rig.base, write("a", "1"))
	refused(t, err, forge.ErrForbidden)
	if got, _ := rig.gs.ref("refs/heads/factory/ruled"); got != rig.base {
		t.Fatalf("ref = %s", got)
	}
}

func TestPusher_AuthorizeRecheckedAtPush(t *testing.T) { // SEC-10, SEC-3
	t.Parallel()
	t.Run("fails at the start of Push", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		var calls atomic.Int32
		p := rig.pusher("a", func(b *github.PushBinding) {
			b.Authorize = func(context.Context) error {
				if calls.Add(1) >= 2 {
					return errors.New("reassigned")
				}
				return nil
			}
		})
		_, err := p.Push(t.Context(), rig.base, write("a", "1"))
		refused(t, err, forge.ErrForbidden)
		if n := rig.gs.posts(); n != 0 {
			t.Errorf("%d POSTs, want none", n)
		}
	})
	t.Run("fails before the mutation", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		var calls atomic.Int32
		p := rig.pusher("a", func(b *github.PushBinding) {
			b.Authorize = func(context.Context) error {
				if calls.Add(1) >= 3 {
					return errors.New("reassigned")
				}
				return nil
			}
		})
		_, err := p.Push(t.Context(), rig.base, write("a", "1"))
		refused(t, err, forge.ErrForbidden)
		if n := len(rig.gs.mutations()); n != 0 {
			t.Errorf("%d updateRefs requests, want none", n)
		}
		if _, ok := rig.gs.ref("refs/heads/factory/a"); ok {
			t.Error("the ref was created")
		}
	})
	t.Run("flips while Deny evaluates", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		var revoked atomic.Bool
		p := rig.pusher("a", func(b *github.PushBinding) {
			b.Policy.Deny = func(string) bool { revoked.Store(true); return false }
			b.Authorize = func(context.Context) error {
				if revoked.Load() {
					return errors.New("revoked while evaluating")
				}
				return nil
			}
		})
		_, err := p.Push(t.Context(), rig.base, write("a", "1"))
		refused(t, err, forge.ErrForbidden)
		if n := len(rig.gs.mutations()); n != 0 {
			t.Errorf("%d updateRefs requests, want none", n)
		}
	})
}

func (r *pushRig) graphqlRequests() int {
	n := 0
	for _, q := range r.gs.requests() {
		if q.Path == "/graphql" {
			n++
		}
	}
	return n
}

func TestPusher_MutationNotReplayedOn401(t *testing.T) { // SEC-10
	t.Parallel()
	rig := newPushRig(t)
	rig.gs.setScript(mutReply{Kind: mut401})
	_, err := rig.pusher("n401").Push(t.Context(), rig.base, write("a", "1"))
	refused(t, err, forge.ErrForbidden)
	if n := rig.graphqlRequests(); n != 1 {
		t.Fatalf("%d mutation requests, want exactly 1", n)
	}
	if got := rig.tok.count(); got != 0 {
		t.Errorf("the token was invalidated %d times: the transport replayed the mutation", got)
	}
	if _, ok := rig.gs.ref("refs/heads/factory/n401"); ok {
		t.Error("the ref was created")
	}
}

// The transport does replay a request that has a replayable body after a 401, which is what makes the mutation's
// missing GetBody meaningful.
func TestPusher_ObjectWritesAreReplayedOn401(t *testing.T) { // SEC-10
	t.Parallel()
	rig := newPushRig(t)
	rig.gs.setFaults(gitFaults{Blob401: 1})
	if _, err := rig.pusher("replay").Push(t.Context(), rig.base, write("a", "1")); err != nil {
		t.Fatal(err)
	}
	if got := rig.tok.count(); got != 1 {
		t.Errorf("token invalidated %d times, want 1", got)
	}
	if n := len(rig.gs.postBodies("/git/blobs")); n != 2 {
		t.Errorf("%d blob POSTs, want the original and one replay", n)
	}
}

type outcomeKind int

const (
	success outcomeKind = iota
	unresolved
	forbidden
	conflict
	rateLimit
)

// requireOutcome checks what a Push returned against the kind of outcome the table expects.
func requireOutcome(t *testing.T, want outcomeKind, sha string, err error, mut gitMutation) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), "SECRET-TEXT")) {
		t.Errorf("the error leaks a secret or GitHub's text: %v", err)
	}
	var up *forge.UnresolvedPushError
	var rl *forge.RateLimitError
	switch want {
	case success:
		if err != nil || sha != mut.After {
			t.Fatalf("Push = %q, %v", sha, err)
		}
	case unresolved:
		if !errors.As(err, &up) || up.Commit != mut.After || !errors.Is(err, forge.ErrIncomplete) || forge.IsPushRefusal(err) {
			t.Fatalf("error = %v, want an UnresolvedPushError for %s", err, mut.After)
		}
		if errors.Is(err, forge.ErrTooLarge) || errors.Is(err, context.Canceled) {
			t.Fatalf("the unresolved error matches its cause: %v", err)
		}
	case forbidden:
		refused(t, err, forge.ErrForbidden)
	case conflict:
		refused(t, err, forge.ErrConflict)
	case rateLimit:
		if !errors.As(err, &rl) || forge.IsPushRefusal(err) {
			t.Fatalf("error = %v, want a RateLimitError", err)
		}
	}
	if sha != "" && err != nil {
		t.Errorf("a failed push returned %q", sha)
	}
}

func TestPusher_OutcomeClassification(t *testing.T) { // SEC-2, COST-3
	t.Parallel()
	tests := []struct {
		name    string
		reply   mutReply
		want    outcomeKind
		applied bool // the server moved the ref
		cancel  bool
		bigBody bool // the client's default body cap, so that an answer past the pusher's own cap is read
	}{
		{"success", mutReply{Kind: mutOK}, success, true, false, false},
		{"500 after applying", mutReply{Kind: mut500Applied}, unresolved, true, false, false},
		{"500 without applying", mutReply{Kind: mut500NotApplied}, unresolved, false, false, false},
		{"blocked until canceled", mutReply{Kind: mutBlock}, unresolved, false, true, false},
		{"typeless root error, ref then advanced", mutReply{Kind: mutTypelessApplied}, unresolved, true, false, false},
		{"field-level error", mutReply{Kind: mutFieldError}, unresolved, true, false, false},
		{"oversized body", mutReply{Kind: mutOversized}, unresolved, true, false, false},
		{"null result and no error", mutReply{Kind: mutNullNoError}, unresolved, true, false, false},
		{"FORBIDDEN", mutReply{Kind: mutForbidden}, forbidden, false, false, false},
		{"UNPROCESSABLE with the ref moved", mutReply{Kind: mutUnprocessable}, conflict, true, false, false},
		{"RATE_LIMITED", mutReply{Kind: mutRateLimited}, rateLimit, false, false, false},
		{"UNPROCESSABLE on creation, the ref still absent", mutReply{Kind: mutUnprocessable}, forbidden, false, false, false},
		{"HTTP 403", mutReply{Kind: mut403}, forbidden, false, false, false},
		{"HTTP 403 rate limit", mutReply{Kind: mut403RateLimit}, rateLimit, false, false, false},
		{"HTTP 403 with Retry-After", mutReply{Kind: mut403RetryAfter}, rateLimit, false, false, false},
		{"HTTP 403 with X-RateLimit-Remaining 0", mutReply{Kind: mut403RemainingZero}, rateLimit, false, false, false},
		{"FORBIDDEN with a result", mutReply{Kind: mutForbiddenWithResult}, unresolved, true, false, false},
		{"UNPROCESSABLE with a result", mutReply{Kind: mutUnprocessableWithResult}, unresolved, true, false, false},
		{"FORBIDDEN at a foreign path", mutReply{Kind: mutForbiddenForeignPath}, unresolved, false, false, false},
		{"result false", mutReply{Kind: mutResultFalse}, unresolved, true, false, false},
		{"result empty object", mutReply{Kind: mutResultEmptyObject}, unresolved, true, false, false},
		{"valid answer padded past the cap", mutReply{Kind: mutOversizedValid}, unresolved, true, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var opts []func(*github.Config)
			if tt.bigBody {
				opts = append(opts, func(c *github.Config) { c.MaxBodyBytes = 0 })
			}
			rig := newPushRig(t, opts...)
			other := rig.gs.seedOn(rig.base, "other", map[string]*gf{"o": {Data: "o"}})
			ctx := t.Context()
			reply := tt.reply
			switch tt.name {
			case "typeless root error, ref then advanced":
				reply.Before = func() { rig.gs.setRef("refs/heads/factory/out", other) }
			case "UNPROCESSABLE with the ref moved":
				reply.Before = func() { rig.gs.setRef("refs/heads/factory/out", other) }
			}
			rig.gs.setScript(reply)
			if tt.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				rig.gs.mu.Lock()
				rig.gs.entered = make(chan struct{}, 1)
				entered := rig.gs.entered
				rig.gs.mu.Unlock()
				go func() { <-entered; cancel() }()
			}
			sha, err := rig.pusher("out").Push(ctx, rig.base, write("a", "1"))
			muts := rig.gs.mutations()
			if len(muts) != 1 {
				t.Fatalf("%d mutations", len(muts))
			}
			requireOutcome(t, tt.want, sha, err, muts[0])
			if tt.name == "HTTP 403 with Retry-After" {
				var rl *forge.RateLimitError
				if !errors.As(err, &rl) || rl.RetryAfter != 30*time.Second {
					t.Errorf("error = %v, want RetryAfter 30s", err)
				}
			}
			_, ok := rig.gs.ref("refs/heads/factory/out")
			if tt.applied != ok {
				t.Errorf("ref exists = %v, want %v", ok, tt.applied)
			}
		})
	}
}

func TestPusher_MutationShape(t *testing.T) { // INTG-1
	t.Parallel()
	rig := newPushRig(t)
	rig.gs.setRef("refs/heads/factory/shape", rig.base)
	sha, err := rig.pusher("shape").Push(t.Context(), rig.base, write("a", "1"))
	if err != nil {
		t.Fatal(err)
	}
	muts := rig.gs.mutations()
	want := []gitMutation{{
		Repo: gitRepoNode, Name: "refs/heads/factory/shape", Before: rig.base, After: sha, Force: false,
		Accept: "application/vnd.github.update-refs-preview+json",
	}}
	if diff := cmp.Diff(want, muts); diff != "" {
		t.Fatalf("mutation (-want +got):\n%s", diff)
	}
	bodies := rig.gs.postBodies("/git/commits")
	if len(bodies) != 1 {
		t.Fatalf("%d commit POSTs", len(bodies))
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(bodies[0]), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"author", "committer"} {
		if _, ok := m[k]; ok {
			t.Errorf("the commit POST carries %s", k)
		}
	}
	if string(m["parents"]) != `["`+rig.base+`"]` {
		t.Errorf("parents = %s", m["parents"])
	}
	// The pre-mutation reads used the exact singular ref route.
	for _, q := range rig.gs.requests() {
		if strings.Contains(q.Path, "/git/refs") {
			t.Errorf("request %s uses the plural refs route", q.Path)
		}
	}
}

func TestPusher_IsNotAMerger(t *testing.T) { // SEC-2
	t.Parallel()
	rig := newPushRig(t)
	var p any = rig.pusher("m")
	if _, ok := p.(forge.MergeQueue); ok {
		t.Error("a pusher implements forge.MergeQueue")
	}
	if _, ok := p.(forge.CheckWriter); ok {
		t.Error("a pusher implements forge.CheckWriter")
	}
	if _, ok := p.(forge.IssueWriter); ok {
		t.Error("a pusher implements forge.IssueWriter")
	}
}

func TestPusher_TokenNeverInErrors(t *testing.T) { // SEC-1, SEC-3
	t.Parallel()
	rig := newPushRig(t)
	p := rig.pusher("tok")
	var errs []error
	for _, c := range []forge.Change{write(".git/x", "x"), write("CODEOWNERS", "x"), {Message: "empty"}} {
		_, err := p.Push(t.Context(), rig.base, c)
		errs = append(errs, err)
	}
	_, err := p.Push(t.Context(), strings.Repeat("7", 40), write("a", "a"))
	errs = append(errs, err)
	_, err = rig.bind("tok", func(b *github.PushBinding) { b.TrustedBase = strings.Repeat("7", 40) })
	errs = append(errs, err)
	for _, err := range errs {
		if err == nil || strings.Contains(err.Error(), secretToken) {
			t.Errorf("error = %v", err)
		}
	}
	for _, q := range rig.gs.requests() {
		if q.Auth != "Bearer "+secretToken {
			t.Errorf("request %s %s carried Authorization %q", q.Method, q.Path, q.Auth)
		}
	}
}

func TestPusher_UnprocessableOnCreation(t *testing.T) { // SEC-2
	t.Parallel()
	t.Run("a rule refuses creation of an absent ref", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		rig.gs.protect("factory/new") // the ref is absent, so the pre-write protection read is skipped
		_, err := rig.pusher("new").Push(t.Context(), rig.base, write("a", "1"))
		refused(t, err, forge.ErrForbidden)
		if n := len(rig.gs.mutations()); n != 1 {
			t.Fatalf("%d mutations, want 1", n)
		}
		if sha, ok := rig.gs.ref("refs/heads/factory/new"); ok {
			t.Fatalf("the ref exists at %s", sha)
		}
	})
	t.Run("an unreadable ref is a conflict", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		rig.gs.setRef("refs/heads/factory/u", rig.base)
		rig.gs.setScript(mutReply{Kind: mutUnprocessable, Before: func() {
			rig.gs.mu.Lock()
			rig.gs.faults.RefRead500 = true
			rig.gs.mu.Unlock()
		}})
		_, err := rig.pusher("u").Push(t.Context(), rig.base, write("a", "1"))
		refused(t, err, forge.ErrConflict)
	})
	t.Run("an update whose ref is now absent is a conflict", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		rig.gs.setRef("refs/heads/factory/gone", rig.base)
		rig.gs.setScript(mutReply{Kind: mutUnprocessable, Before: func() {
			rig.gs.mu.Lock()
			delete(rig.gs.refs, "refs/heads/factory/gone")
			rig.gs.mu.Unlock()
		}})
		_, err := rig.pusher("gone").Push(t.Context(), rig.base, write("a", "1"))
		refused(t, err, forge.ErrConflict)
	})
}

// ctxFailingAuth is an Authorize that cancels ctx and fails with an error of the given mode on its failAt-th call.
func ctxFailingAuth(cancel context.CancelFunc, calls *atomic.Int32, failAt int32, mode string) func(context.Context) error {
	return func(c context.Context) error {
		if calls.Add(1) != failAt {
			return nil
		}
		cancel()
		switch mode {
		case "canceled":
			return c.Err()
		case "wrapped deadline":
			return errors.Join(errors.New("check"), context.DeadlineExceeded)
		}
		return errors.New("lookup failed")
	}
}

func TestPusher_AuthorizeContextErrors(t *testing.T) { // SEC-10
	t.Parallel()
	for _, failAt := range []int32{1, 2, 3} { // bind, the start of Push, just before the mutation
		for _, mode := range []string{"canceled", "wrapped deadline", "other error after cancel"} {
			t.Run(fmt.Sprintf("%s at call %d", mode, failAt), func(t *testing.T) {
				t.Parallel()
				rig := newPushRig(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				auth := ctxFailingAuth(cancel, new(atomic.Int32), failAt, mode)
				var err error
				if failAt == 1 {
					_, err = rig.c.Pusher(ctx, github.PushBinding{
						Repo: forge.RepoID(repoID), Ref: "refs/heads/factory/ctx", TrustedBase: rig.base,
						Policy: forge.PushPolicy{Deny: denyProtected}, Authorize: auth,
					})
				} else {
					p := rig.pusher("ctx", func(b *github.PushBinding) { b.Authorize = auth })
					_, err = p.Push(ctx, rig.base, write("a", "1"))
				}
				want := context.Canceled
				if mode == "wrapped deadline" {
					want = context.DeadlineExceeded
				}
				if !errors.Is(err, want) || errors.Is(err, forge.ErrForbidden) || forge.IsPushRefusal(err) {
					t.Fatalf("error = %v, want %v and no refusal", err, want)
				}
				if n := len(rig.gs.mutations()); n != 0 {
					t.Errorf("%d mutations", n)
				}
			})
		}
	}
}

func TestPusher_BindErrorPrefix(t *testing.T) { // SEC-10
	t.Parallel()
	rig := newPushRig(t)
	_, err := rig.bind("p", func(b *github.PushBinding) {
		b.Authorize = func(context.Context) error { return errors.New("revoked") }
	})
	if err == nil || !strings.HasPrefix(err.Error(), "github: ") {
		t.Fatalf("error = %v, want a github: prefix", err)
	}
}

func TestPusher_DefaultBranchChangesAfterBind(t *testing.T) { // SEC-2, SEC-11
	t.Parallel()
	rig := newPushRig(t)
	p := rig.pusher("x")
	rig.gs.mu.Lock()
	rig.gs.defaultBranch = "factory/x"
	rig.gs.mu.Unlock()
	_, err := p.Push(t.Context(), rig.base, write("a", "1"))
	refused(t, err, forge.ErrForbidden)
	if n := rig.gs.posts(); n != 0 {
		t.Errorf("%d POSTs, want none", n)
	}
}

func TestPusher_RepoNodeIDChangesAfterBind(t *testing.T) { // SEC-2, SEC-11
	t.Parallel()
	rig := newPushRig(t)
	p := rig.pusher("n")
	rig.gs.mu.Lock()
	rig.gs.nodeID = "R_kgDOother"
	rig.gs.mu.Unlock()
	_, err := p.Push(t.Context(), rig.base, write("a", "1"))
	if !errors.Is(err, forge.ErrIncomplete) || forge.IsPushRefusal(err) {
		t.Fatalf("error = %v, want ErrIncomplete and no refusal", err)
	}
	if n := rig.gs.posts(); n != 0 {
		t.Errorf("%d POSTs, want none", n)
	}
}

func TestPusher_PolicyChangesDuringPush(t *testing.T) { // SEC-3, SEC-11
	t.Parallel()
	rig := newPushRig(t)
	var mu sync.Mutex
	seen := map[string]bool{}
	p := rig.pusher("late", func(b *github.PushBinding) {
		b.Policy.Deny = func(path string) bool {
			mu.Lock()
			defer mu.Unlock()
			first := !seen[path]
			seen[path] = true
			return !first // the protected list grew after the first look
		}
	})
	_, err := p.Push(t.Context(), rig.base, write("a", "1"))
	refused(t, err, forge.ErrForbidden)
	if n := len(rig.gs.mutations()); n != 0 {
		t.Errorf("%d mutations, want none", n)
	}
	if _, ok := rig.gs.ref("refs/heads/factory/late"); ok {
		t.Error("the ref was created")
	}
}

func TestPusher_SymlinkAndGitlinkParentsRefused(t *testing.T) { // SEC-3
	t.Parallel()
	for name, f := range map[string]*gf{
		"symlink": {Data: "/etc/passwd", Mode: modeLink},
		"gitlink": {Data: "submodule", Mode: modeGitlink},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newPushRig(t)
			parent := rig.gs.seedOn(rig.base, "evil", map[string]*gf{"evil": f})
			rig.gs.setRef("refs/heads/factory/m", parent) // a ref exists there, so the base-only creation rule is not what refuses
			_, err := rig.pusher("m").Push(t.Context(), parent, write("unrelated.txt", "u"))
			refused(t, err, forge.ErrForbidden)
			if !strings.Contains(err.Error(), "evil") || strings.Contains(err.Error(), "/etc/passwd") {
				t.Errorf("error %q must name the path and not the content", err)
			}
			if n := rig.gs.posts(); n != 0 {
				t.Errorf("%s: %d POST requests, want none", name, n)
			}
			if sha, _ := rig.gs.ref("refs/heads/factory/m"); sha != parent {
				t.Errorf("%s: the ref moved to %s", name, sha)
			}
		})
	}
}

func TestPusher_BranchReadMalformed(t *testing.T) { // SEC-2
	t.Parallel()
	for name, f := range map[string]gitFaults{
		"no protected field": {BranchNoProtected: true},
		"wrong branch name":  {BranchWrongName: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newPushRig(t)
			rig.gs.setRef("refs/heads/factory/b", rig.base)
			rig.gs.setFaults(f)
			_, err := rig.pusher("b").Push(t.Context(), rig.base, write("a", "1"))
			if !errors.Is(err, forge.ErrIncomplete) || forge.IsPushRefusal(err) {
				t.Fatalf("error = %v, want ErrIncomplete and no refusal", err)
			}
			if n := rig.gs.posts(); n != 0 {
				t.Errorf("%d POSTs, want none", n)
			}
		})
	}
}

func TestPusher_ReadOnlyTokenCannotPush(t *testing.T) { // SEC-3
	t.Parallel()
	const ro = "ghs_read-only-token"
	rig := newPushRig(t, func(c *github.Config) { c.Tokens = &invalidatingToken{value: ro} })
	rig.gs.mu.Lock()
	rig.gs.readOnlyToken = ro
	rig.gs.mu.Unlock()
	_, err := rig.pusher("ro").Push(t.Context(), rig.base, write("a", "1"))
	refused(t, err, forge.ErrForbidden)
	if n := len(rig.gs.mutations()); n != 0 {
		t.Errorf("%d mutations applied", n)
	}
	if _, ok := rig.gs.ref("refs/heads/factory/ro"); ok {
		t.Error("the ref was created")
	}
	if strings.Contains(err.Error(), ro) {
		t.Errorf("the error leaks the token: %v", err)
	}
}

func manyWrites(n int) forge.Change {
	c := forge.Change{Message: "m"}
	for i := range n {
		c.Writes = append(c.Writes, forge.FileWrite{Path: fmt.Sprintf("many/f%03d.txt", i), Data: fmt.Appendf(nil, "content %d", i)})
	}
	return c
}

func TestPusher_PerPushUploadCap(t *testing.T) { // SEC-1, COST-3
	t.Parallel()
	t.Run("exactly at the blob cap", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t, func(c *github.Config) { c.MaxPushBlobs = 3 })
		if _, err := rig.pusher("cap").Push(t.Context(), rig.base, manyWrites(3)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("one over the blob cap", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t, func(c *github.Config) { c.MaxPushBlobs = 3 })
		_, err := rig.pusher("cap").Push(t.Context(), rig.base, manyWrites(4))
		refused(t, err, forge.ErrTooLarge)
		rig.noEffect("over the blob cap", "refs/heads/factory/cap")
	})
	t.Run("identical contents count once", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t, func(c *github.Config) { c.MaxPushBlobs = 1 })
		change := forge.Change{Message: "m"}
		for i := range 5 {
			change.Writes = append(change.Writes, forge.FileWrite{Path: fmt.Sprintf("same/f%d.txt", i), Data: []byte("same")})
		}
		if _, err := rig.pusher("cap").Push(t.Context(), rig.base, change); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("exactly at the byte cap", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t, func(c *github.Config) { c.MaxPushBytes = 10 })
		change := forge.Change{Message: "m", Writes: []forge.FileWrite{{Path: "a", Data: []byte("12345")}, {Path: "b", Data: []byte("67890")}}}
		if _, err := rig.pusher("cap").Push(t.Context(), rig.base, change); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("one over the byte cap", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t, func(c *github.Config) { c.MaxPushBytes = 10 })
		change := forge.Change{Message: "m", Writes: []forge.FileWrite{{Path: "a", Data: []byte("12345")}, {Path: "b", Data: []byte("678901")}}}
		_, err := rig.pusher("cap").Push(t.Context(), rig.base, change)
		refused(t, err, forge.ErrTooLarge)
		rig.noEffect("over the byte cap", "refs/heads/factory/cap")
	})
	t.Run("identical contents count once toward bytes", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t, func(c *github.Config) { c.MaxPushBytes = 5 })
		change := forge.Change{Message: "m", Writes: []forge.FileWrite{{Path: "a", Data: []byte("12345")}, {Path: "b", Data: []byte("12345")}}}
		if _, err := rig.pusher("cap").Push(t.Context(), rig.base, change); err != nil {
			t.Fatal(err)
		}
	})
}

// fileThenDirParent returns a commit on the rig's base whose tree has file x.
func (r *pushRig) fileXParent() string {
	return r.gs.seedOn(r.base, "x as a file", map[string]*gf{"x": {Data: "1"}})
}

func TestPusher_ParentThatReplacedFileWithDirectory(t *testing.T) { // SEC-3
	t.Parallel()
	rig := newPushRig(t)
	parent := rig.gs.seedOn(rig.fileXParent(), "x as a directory", map[string]*gf{"x": nil, "x/y": {Data: "2"}})
	rig.gs.setRef("refs/heads/factory/dir", parent)
	sha, err := rig.pusher("dir").Push(t.Context(), parent, write("unrelated.txt", "u"))
	if err != nil {
		t.Fatal(err)
	}
	files := rig.gs.files(sha)
	if _, ok := files["x/y"]; !ok || files["unrelated.txt"].SHA == "" {
		t.Errorf("stored tree = %v, want x/y and unrelated.txt", files)
	}
}

func TestPusher_FileToDirectoryReplacement(t *testing.T) { // INTG-1
	t.Parallel()
	rig := newPushRig(t)
	parent := rig.fileXParent()
	rig.gs.setRef("refs/heads/factory/repl", parent)
	sha, err := rig.pusher("repl").Push(t.Context(), parent, forge.Change{
		Message: "m", Writes: []forge.FileWrite{{Path: "x/y", Data: []byte("2")}}, Deletes: []string{"x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	files := rig.gs.files(sha)
	if _, ok := files["x"]; ok {
		t.Error("the stored tree still has file x")
	}
	if _, ok := files["x/y"]; !ok {
		t.Error("the stored tree has no x/y")
	}
}

func TestPusher_TreeListingForAnotherTreeIncomplete(t *testing.T) { // SEC-1
	t.Parallel()
	rig := newPushRig(t)
	rig.gs.setFaults(gitFaults{WrongTreeListing: true})
	_, err := rig.pusher("wt").Push(t.Context(), rig.base, write("a", "1"))
	if !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("error = %v, want ErrIncomplete", err)
	}
	if n := rig.gs.posts(); n != 0 {
		t.Errorf("%d POSTs, want none", n)
	}
	if _, err := rig.c.Tree(t.Context(), forge.RepoID(repoID), rig.base); !errors.Is(err, forge.ErrIncomplete) {
		t.Errorf("Client.Tree error = %v, want ErrIncomplete", err)
	}
}

func TestPusher_DefaultBranchMissing(t *testing.T) { // SEC-2
	t.Parallel()
	t.Run("at bind", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		rig.gs.setFaults(gitFaults{NoDefaultBranch: true})
		if _, err := rig.bind("db"); !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("bind error = %v, want ErrIncomplete", err)
		}
	})
	t.Run("after bind", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		p := rig.pusher("db")
		rig.gs.setFaults(gitFaults{NoDefaultBranch: true})
		_, err := p.Push(t.Context(), rig.base, write("a", "1"))
		if !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("error = %v, want ErrIncomplete", err)
		}
		if n := rig.gs.posts(); n != 0 {
			t.Errorf("%d POSTs, want none", n)
		}
	})
}

func TestPusher_DuplicatePathInReadBackIncomplete(t *testing.T) { // SEC-1
	t.Parallel()
	rig := newPushRig(t)
	rig.gs.setFaults(gitFaults{DuplicateStored: true})
	_, err := rig.pusher("dup").Push(t.Context(), rig.base, write("a", "1"))
	if !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("error = %v, want ErrIncomplete", err)
	}
	if n := len(rig.gs.mutations()); n != 0 {
		t.Errorf("%d mutations, want none", n)
	}
	if sha, ok := rig.gs.ref("refs/heads/factory/dup"); ok {
		t.Errorf("the ref exists at %s", sha)
	}
}

func TestPusher_CreationParentMustBeTrustedBase(t *testing.T) { // SEC-2, SEC-3
	t.Parallel()
	for _, name := range []string{"another change's head", "clean descendant"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newPushRig(t)
			parent := rig.gs.seedOn(rig.base, name, map[string]*gf{"f.txt": {Data: "d"}})
			_, err := rig.pusher("start").Push(t.Context(), parent, write("README", "hello"))
			refused(t, err, forge.ErrForbidden)
			rig.noEffect(name, "refs/heads/factory/start")
			if n := len(rig.gs.mutations()); n != 0 {
				t.Errorf("%d mutations, want none", n)
			}
		})
	}
	t.Run("unknown parent", func(t *testing.T) {
		t.Parallel()
		rig := newPushRig(t)
		_, err := rig.pusher("start").Push(t.Context(), strings.Repeat("5", 40), write("README", "hello"))
		refused(t, err, forge.ErrNotFound)
	})
}

func TestPusher_DirectoryToFileReplacement(t *testing.T) { // INTG-1
	t.Parallel()
	rig := newPushRig(t)
	parent := rig.gs.seedOn(rig.base, "x as a directory", map[string]*gf{"x/y": {Data: "2"}})
	rig.gs.setRef("refs/heads/factory/d2f", parent)
	sha, err := rig.pusher("d2f").Push(t.Context(), parent, forge.Change{
		Message: "m", Writes: []forge.FileWrite{{Path: "x", Data: []byte("1")}}, Deletes: []string{"x/y"},
	})
	if err != nil {
		t.Fatal(err)
	}
	files := rig.gs.files(sha)
	if f, ok := files["x"]; !ok || f.Mode != modeFile {
		t.Errorf("x = %+v, %v, want a blob", f, ok)
	}
	if _, ok := files["x/y"]; ok {
		t.Error("the stored tree still has x/y")
	}
}

func TestPusher_TreeListingWithoutTreeKeyIncomplete(t *testing.T) { // SEC-1
	t.Parallel()
	rig := newPushRig(t)
	// The parent deleted a protected file, which only a listing of the parent shows.
	parent := rig.gs.seedOn(rig.base, "drops CODEOWNERS", map[string]*gf{"CODEOWNERS": nil})
	rig.gs.setRef("refs/heads/factory/nokey", parent)
	rig.gs.setFaults(gitFaults{NoTreeKey: true})
	_, err := rig.pusher("nokey").Push(t.Context(), parent, write("a", "1"))
	if !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("error = %v, want ErrIncomplete", err)
	}
	if n := rig.gs.posts(); n != 0 {
		t.Errorf("%d POSTs, want none", n)
	}
	if sha, _ := rig.gs.ref("refs/heads/factory/nokey"); sha != parent {
		t.Errorf("the ref moved to %s", sha)
	}
}
