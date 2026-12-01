// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// ---- CON-6: the tree probe ----

func TestProtectedPath_HarmlessDirectoryChangesPass(t *testing.T) { // CON-6
	t.Parallel()
	tests := []struct {
		name string
		base map[string]string
		mod  func(*tree)
	}{
		{"first file in a new docs directory", baseFiles(), put("docs/guide.md", "x\n")},
		{"dependabot.yml with no .github yet", baseFiles(), put(".github/dependabot.yml", "version: 2\n")},
		{"a file in .github with no workflows yet", baseFiles(), put(".github/ISSUE_TEMPLATE/bug.md", "x\n")},
		{"delete the last file under docs", with(baseFiles(), "docs/guide.md"), rm("docs/guide.md")},
		{"delete the last file under .github", with(baseFiles(), ".github/dependabot.yml"), rm(".github/dependabot.yml")},
		{"first file under .github/actions", with(baseFiles(), ".github/dependabot.yml"), put(".github/actions-notes.md", "x\n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newTree(tt.base))
			d := r.eval(r.edit(tt.mod))
			d.want(t, GateProtectedPath, Pass, ReasonNone)
			d.want(t, GatePathAccess, Pass, ReasonNone)
		})
	}
}

func with(m map[string]string, k string) map[string]string {
	m[k] = "x\n"
	return m
}

func TestProtectedPath_NonDirectoryAtADirectoryLocationBlocks(t *testing.T) { // CON-6
	t.Parallel()
	dirs := baseFiles()
	dirs[".github/workflows/ci.yml"] = "on: push\n"
	dirs[".github/dependabot.yml"] = "version: 2\n"
	dirs["docs/guide.md"] = "x\n"
	tests := []struct {
		name string
		base map[string]string
		mod  func(*tree)
		loc  string
	}{
		{".github directory to symlink", dirs, func(t *tree) { t.rm(".github"); t.link(".github", "x") }, ".github"},
		{".github/workflows directory to symlink", dirs, func(t *tree) { t.rm(".github/workflows"); t.link(".github/workflows", "x") }, ".github/workflows"},
		{"docs directory to symlink", dirs, func(t *tree) { t.rm("docs"); t.link("docs", "x") }, "docs"},
		{"docs directory to a file", dirs, func(t *tree) { t.rm("docs"); t.put("docs", "x") }, "docs"},
		{".github directory to a file", dirs, func(t *tree) { t.rm(".github"); t.put(".github", "x") }, ".github"},
		{"absent .github to symlink", baseFiles(), link(".github", "x"), ".github"},
		{"absent docs to symlink", baseFiles(), link("docs", "x"), "docs"},
		{"absent docs to gitlink", baseFiles(), func(t *tree) { t.gitlink("docs") }, "docs"},
		{"absent .github to gitlink", baseFiles(), func(t *tree) { t.gitlink(".github") }, ".github"},
		{"absent .github/workflows to gitlink", with(baseFiles(), ".github/dependabot.yml"), func(t *tree) { t.gitlink(".github/workflows") }, ".github/workflows"},
		{"absent .github/workflows to symlink", with(baseFiles(), ".github/dependabot.yml"), link(".github/workflows", "x"), ".github/workflows"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, newTree(tt.base))
			d := r.eval(r.edit(tt.mod))
			res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
			if !contains(res.Paths, tt.loc) {
				t.Errorf("paths = %q, want %q among them", res.Paths, tt.loc)
			}
		})
	}
}

// A protected location that is a symlink or a submodule, or lies below one, at either revision blocks, even when the
// change touches none of it: editing the target through another path is editing the protected file.
func TestProtectedPath_IndirectLocationBlocks(t *testing.T) { // CON-6
	t.Parallel()
	t.Run("workflows symlinked in the baseline", func(t *testing.T) {
		t.Parallel()
		base := newTree(baseFiles())
		base.put("ci/wf/ci.yml", "on: push\n")
		base.link(".github/workflows", "../ci/wf")
		r := newRig(t, base)
		d := r.eval(r.edit(put("ci/wf/ci.yml", "on: push\njobs: {evil: {}}\n")))
		res := d.want(t, GateProtectedPath, Blocked, ReasonProtectedIndirect)
		if !contains(res.Paths, ".github/workflows") {
			t.Errorf("paths = %q", res.Paths)
		}
		if d.Disposition != Blocked {
			t.Errorf("decision = %s", d.Disposition)
		}
	})
	t.Run("submodule at workflows in the baseline", func(t *testing.T) {
		t.Parallel()
		base := newTree(baseFiles())
		base.gitlink(".github/workflows")
		r := newRig(t, base)
		d := r.eval(r.edit(put("README.md", "x\n")))
		d.want(t, GateProtectedPath, Blocked, ReasonProtectedIndirect)
	})
	t.Run("a symlinked actions directory", func(t *testing.T) {
		t.Parallel()
		base := newTree(baseFiles())
		base.link(".github/actions", "../ci/actions")
		r := newRig(t, base)
		res := r.eval(r.edit(put("README.md", "x\n"))).want(t, GateProtectedPath, Blocked, ReasonProtectedIndirect)
		if !contains(res.Paths, ".github/actions") {
			t.Errorf("paths = %q", res.Paths)
		}
	})
	t.Run("at the candidate only", func(t *testing.T) {
		t.Parallel()
		r := standard(t)
		r.eval(r.edit(link("docs", "x"))).want(t, GateProtectedPath, Blocked, ReasonProtectedPath)
	})
	t.Run("an ordinary repository is not indirect", func(t *testing.T) {
		t.Parallel()
		r := standard(t)
		d := r.eval(r.edit(put("README.md", "x\n")))
		d.want(t, GateProtectedPath, Pass, ReasonNone)
	})
}

// ---- CON-7: folded variants are not routed to another owner ----

func TestPathAccess_FoldedVariantsAreAmbiguousNotApproved(t *testing.T) { // CON-7, SEC-10
	t.Parallel()
	variants := map[string]string{
		"case":           "API/billing/spec.yml",
		"zero-width":     "a\u200bpi/billing/spec.yml",
		"trailing dot":   "api./billing/spec.yml",
		"combining mark": "ap\u0301i/billing/spec.yml",
	}
	for name, p := range variants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := standard(t)
			d := r.eval(r.edit(put(p, "x\n")))
			res := d.want(t, GatePathAccess, Blocked, ReasonAmbiguousPath)
			if diff := cmp.Diff([]string{p}, res.Paths); diff != "" {
				t.Errorf("paths (-want +got):\n%s", diff)
			}
			if d.Disposition != Blocked || len(d.RequiredApprovals) != 0 {
				t.Errorf("decision %s with approvals %v: a folded read-only path must never ask an owner", d.Disposition, d.RequiredApprovals)
			}
		})
	}
	t.Run("the literal path asks the true owner", func(t *testing.T) {
		t.Parallel()
		r := standard(t)
		s := r.snap(r.edit(put("api/billing/spec.yml", "x\n")))
		d := Evaluate(s, nil)
		d.want(t, GatePathAccess, NeedsAuthorization, ReasonPathException)
		if len(d.RequiredApprovals) != 1 || d.RequiredApprovals[0].Revision != s.exceptionRevision("rule:4", []string{"api/billing/spec.yml"}) {
			t.Errorf("approvals = %+v, want the one for rule:4", d.RequiredApprovals)
		}
	})
}

type denials struct{}

func (denials) Append(context.Context, audit.Record) (audit.Entry, error) { return audit.Entry{}, nil }

// The targets Evaluate returns are authorized by the real role source and authorizer: the owner of the rule asks, a
// bystander and the owner of another rule are denied.
func TestPathAccess_RequiredApprovalsAreAuthorizedByTheTrueOwnerOnly(t *testing.T) { // CON-7, SEC-10
	t.Parallel()
	r := standard(t)
	ctx := t.Context()
	actor := func(login string) forge.Actor {
		a, err := r.fg.AddActor(ctx, login, forge.ActorUser)
		if err != nil {
			t.Fatal(err)
		}
		if err = r.fg.SetRepoPermission(ctx, r.repo, a.ID, forge.PermWrite); err != nil {
			t.Fatal(err)
		}
		return a
	}
	bob, carol, mallory := actor("bob"), actor("carol"), actor("mallory")
	now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	az, err := authz.New(authz.Config{Forge: bob.Forge, InstallID: "inst-1"}, codeowners.NewRoleSource(r.trusted.Owners, r.fg), denials{}, now)
	if err != nil {
		t.Fatal(err)
	}
	d := r.eval(r.edit(put("api/billing/spec.yml", "x\n"), put("api/other/spec.yml", "x\n")))
	if len(d.RequiredApprovals) != 2 {
		t.Fatalf("approvals = %+v", d.RequiredApprovals)
	}
	byPath := map[string]authz.Target{}
	for _, tg := range d.RequiredApprovals {
		byPath[tg.Paths[0]] = tg
	}
	check := func(who forge.Actor, tg authz.Target) error {
		dec := authz.Decision{
			ID: "fake:issue-comment:" + who.ID, Channel: authz.ChannelIssueComment, Authenticated: true,
			Principal: authz.Principal{Forge: who.Forge, ID: who.ID, Login: who.Login, Kind: authz.PrincipalUser},
			Location:  authz.Location{Scope: tg.Scope, Subject: tg.Subject}, Operation: tg.Operation, Revision: tg.Revision,
			Integrity: authz.IntegrityOriginal, Created: now(),
		}
		return az.Check(ctx, dec, tg)
	}
	billing, other := byPath["api/billing/spec.yml"], byPath["api/other/spec.yml"]
	if err := check(bob, billing); err != nil {
		t.Errorf("@bob on the rule:4 target: %v, want authorized", err)
	}
	if err := check(carol, other); err != nil {
		t.Errorf("@carol on the catch-all target: %v, want authorized", err)
	}
	for name, c := range map[string]struct {
		who forge.Actor
		tg  authz.Target
	}{
		"@carol on the rule:4 target":  {carol, billing},
		"@bob on the catch-all target": {bob, other},
		"a bystander on the rule:4":    {mallory, billing},
		"a bystander on the catch-all": {mallory, other},
	} {
		var de *authz.DeniedError
		if err := check(c.who, c.tg); !errors.As(err, &de) {
			t.Errorf("%s: %v, want a denial", name, err)
		}
	}
}

func TestPathAccess_ExceptionRevisionBindsRuleRepoAndOwnersRevision(t *testing.T) { // CON-7, SEC-10
	t.Parallel()
	r := standard(t)
	s := r.snap(r.edit(put("api/billing/spec.yml", "x\n")))
	paths := []string{"api/billing/spec.yml"}
	want := s.exceptionRevision("rule:4", paths)
	variants := map[string]string{}
	variants["rule key"] = s.exceptionRevision("rule:1", paths)
	variants["paths"] = s.exceptionRevision("rule:4", []string{"api/billing/spec.yml", "api/billing/x.yml"})
	for name, mod := range map[string]func(*Snapshot){
		"repo":                func(s *Snapshot) { s.repo = "other" },
		"codeowners revision": func(s *Snapshot) { s.ownersRevision = strings.Repeat("a", 40) },
		"policy revision":     func(s *Snapshot) { s.policyRevision = strings.Repeat("a", 40) },
		"install revision":    func(s *Snapshot) { s.installRevision = strings.Repeat("a", 40) },
		"head":                func(s *Snapshot) { s.prHead = strings.Repeat("a", 40) },
		"change":              func(s *Snapshot) { s.change = "other" },
		"pull request":        func(s *Snapshot) { s.pr++ },
		"forge":               func(s *Snapshot) { s.forge = "other" },
	} {
		c := *s
		mod(&c)
		variants[name] = c.exceptionRevision("rule:4", paths)
	}
	seen := map[string]string{want: "original"}
	for name, got := range variants {
		if prev, dup := seen[got]; dup {
			t.Errorf("revision of %q equals the one of %q: the field is not bound", name, prev)
		}
		seen[got] = name
	}
	// Two groups with identical paths under different rules have different revisions.
	if s.exceptionRevision("rule:1", paths) == s.exceptionRevision("rule:4", paths) {
		t.Error("identical paths under different rules share a revision")
	}
}

// ---- INT-19, SEC-1: bounded work, cancellation and budgets ----

// spyForge records every blob read of the trees it hands out.
type spyForge struct {
	Forge
	mu     sync.Mutex
	reads  []string
	onRead func(path string)
}

func (s *spyForge) Tree(ctx context.Context, repo forge.RepoID, sha string) (fs.FS, error) {
	t, err := s.Forge.Tree(ctx, repo, sha)
	if err != nil {
		return nil, err
	}
	l, ok := t.(linkedFS)
	if !ok {
		return nil, fmt.Errorf("spyForge: the wrapped tree cannot list links: %w", forge.ErrUnsupported)
	}
	return spyFS{linkedFS: l, s: s}, nil
}

// linkedFS is a tree that lists its links and reports gitlink commits, as the shape collector requires.
type linkedFS interface {
	fs.FS
	Links() []string
	GitlinkCommit(name string) (string, error)
}

func (s *spyForge) note(name string) {
	s.mu.Lock()
	s.reads = append(s.reads, name)
	s.mu.Unlock()
	if s.onRead != nil {
		s.onRead(name)
	}
}

func (s *spyForge) readPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reads)
}

type spyFS struct {
	linkedFS
	s *spyForge
}

func (f spyFS) Open(name string) (fs.File, error) { f.s.note(name); return f.linkedFS.Open(name) }
func (f spyFS) ReadFile(name string) ([]byte, error) {
	f.s.note(name)
	return fs.ReadFile(f.linkedFS, name)
}

func (f spyFS) ReadDir(name string) ([]fs.DirEntry, error) {
	f.s.note("dir:" + name)
	return fs.ReadDir(f.linkedFS, name)
}
func (f spyFS) Lstat(name string) (fs.FileInfo, error) { return fs.Lstat(f.linkedFS, name) }
func (f spyFS) ReadLink(name string) (string, error)   { return fs.ReadLink(f.linkedFS, name) }
func manyFiles(r *rig, n int) *tree {
	return r.edit(func(t *tree) {
		for i := range n {
			t.put(fmt.Sprintf("svc/a/g/f%d.txt", i), lines2("line", 10))
		}
	})
}

func lines2(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s %d\n", prefix, i)
	}
	return b.String()
}

func TestCollect_CancelledContextStopsCollecting(t *testing.T) { // SEC-1
	t.Parallel()
	r := standard(t)
	in := r.change(manyFiles(r, 200))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	spy := &spyForge{Forge: r.fg, onRead: func(string) { cancel() }}
	s, err := Collect(ctx, spy, in, r.trusted)
	if !errors.Is(err, context.Canceled) || s != nil {
		t.Fatalf("Collect = %v, %v; want context.Canceled and no snapshot", s, err)
	}
	if n := len(spy.readPaths()); n > 2 {
		t.Errorf("%d blob reads after the context was cancelled", n)
	}
}

func TestCollect_CancelledContextStopsTheProbeAndAttributes(t *testing.T) { // SEC-1
	t.Parallel()
	r := standard(t)
	in := r.change(manyFiles(r, 5))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s, err := Collect(ctx, r.fg, in, r.trusted); !errors.Is(err, context.Canceled) || s != nil {
		t.Errorf("Collect with a cancelled context = %v, %v", s, err)
	}
}

func TestCollect_NamesDecideBeforeAnyBlobIsRead(t *testing.T) { // INT-19, SEC-1
	t.Parallel()
	files := baseFiles()
	files[".gitattributes"] = "*.pb.go linguist-generated\n"
	files["svc/a/go.sum"] = lines2("old", 50)
	files["svc/a/testdata/in.txt"] = lines2("old", 50)
	files["svc/a/api.pb.go"] = lines2("old", 50)
	files["svc/a/fixtures/data.json"] = lines2("old", 50)
	r := newRig(t, newTree(files))
	in := r.change(r.edit(put("svc/a/go.sum", lines2("new", 50)), put("svc/a/testdata/in.txt", lines2("new", 50)),
		put("svc/a/api.pb.go", lines2("new", 50)), put("svc/a/fixtures/data.json", lines2("new", 50)), put("svc/a/hand.go", "package a\n")))
	spy := &spyForge{Forge: r.fg}
	s, err := Collect(t.Context(), spy, in, r.trusted)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range spy.readPaths() {
		if p != ".gitattributes" && p != "svc/a/hand.go" {
			t.Errorf("blob %q was read although its name or attribute excluded it", p)
		}
	}
	if got := Evaluate(s, nil).result(t, GateReviewBudget).Detail.Lines; got != 1 {
		t.Errorf("lines = %d, want 1", got)
	}
}

func TestCollect_OversizedBlobsAreMeasuredNeverOpened(t *testing.T) { // SEC-1
	t.Parallel()
	files := baseFiles()
	files[".gitattributes"] = "*.pb.go linguist-generated\n" + strings.Repeat("# padding\n", 20)
	files["svc/a/f.txt"] = lines2("old", 50)
	r := newRig(t, newTree(files))
	in := r.change(r.edit(put("svc/a/f.txt", lines2("new", 50))))
	lim := defaultLimits()
	lim.maxBlob, lim.maxAttrBytes = 100, 20
	spy := &spyForge{Forge: r.fg}
	s, err := collect(t.Context(), spy, in, r.trusted, lim)
	if err != nil {
		t.Fatal(err)
	}
	if reads := spy.readPaths(); len(reads) != 0 {
		t.Errorf("read %q: a blob over its size limit must not be opened", reads)
	}
	res := Evaluate(s, nil).result(t, GateReviewBudget)
	size := len(lines2("old", 50)) + len(lines2("new", 50))
	if !res.Detail.Uncertain || res.Detail.Lines != size {
		t.Errorf("detail = %+v, want the size in bytes %d, uncertain", res.Detail, size)
	}
}

func TestCollect_BlobBudgetsStopReadingAndFallBackToSize(t *testing.T) { // SEC-1, INT-19
	t.Parallel()
	r := standard(t)
	in := r.change(manyFiles(r, 20))
	one := len(lines2("line", 10))
	for name, mod := range map[string]func(*limits){
		"reads": func(l *limits) { l.maxReads = 3 },
		"bytes": func(l *limits) { l.maxBytes = int64(one * 3) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lim := defaultLimits()
			mod(&lim)
			spy := &spyForge{Forge: r.fg}
			s, err := collect(t.Context(), spy, in, r.trusted, lim)
			if err != nil {
				t.Fatal(err)
			}
			if n := len(spy.readPaths()); n > 3 {
				t.Errorf("%d blob reads, the budget allows 3", n)
			}
			res := Evaluate(s, nil).result(t, GateReviewBudget)
			// 3 files read in full (10 lines each), 17 bounded by their size in bytes.
			if want := 3*10 + 17*one; !res.Detail.Uncertain || res.Detail.Lines != want {
				t.Errorf("detail = %+v, want %d lines, uncertain", res.Detail, want)
			}
		})
	}
}

func adversarialAttributes() string {
	var b strings.Builder
	line := "*" + strings.Repeat("a", 125) + "b linguist-generated\n"
	for b.Len()+len(line) < 64<<10 {
		b.WriteString(line)
	}
	return b.String()
}

func TestCollect_AttributeMatchingIsChargedToTheWorkBudget(t *testing.T) { // SEC-1
	t.Parallel()
	lim := defaultLimits()
	t.Run("long patterns and deep paths", func(t *testing.T) {
		t.Parallel()
		base := baseFiles()
		base[".gitattributes"] = adversarialAttributes()
		r := newRig(t, newTree(base))
		deep := "svc/a/" + strings.Join(slices.Repeat([]string{strings.Repeat("a", 250)}, 15), "/")
		s := r.snap(r.edit(func(tt *tree) {
			for i := range 50 {
				tt.put(fmt.Sprintf("%s/f%d.go", deep, i), "package a\n")
			}
		}))
		if s.work > lim.totalWork+1_000_000 || !s.uncertain {
			t.Errorf("work = %d (budget %d), uncertain = %v", s.work, lim.totalWork, s.uncertain)
		}
	})
	t.Run("nested files in many ancestors", func(t *testing.T) {
		t.Parallel()
		base := baseFiles()
		attrs := adversarialAttributes()
		dir := "svc/a"
		base[".gitattributes"], base["svc/.gitattributes"], base["svc/a/.gitattributes"] = attrs, attrs, attrs
		for range 14 {
			dir += "/" + strings.Repeat("a", 250)
			base[dir+"/.gitattributes"] = attrs
		}
		r := newRig(t, newTree(base))
		s := r.snap(r.edit(func(tt *tree) {
			for i := range 20 {
				tt.put(fmt.Sprintf("%s/f%d.go", dir, i), "package a\n")
			}
		}))
		if s.work > lim.totalWork+1_000_000 || !s.uncertain {
			t.Errorf("work = %d (budget %d), uncertain = %v", s.work, lim.totalWork, s.uncertain)
		}
	})
}

// ---- INT-19, INT-18: evidence comes from merged content ----

// An earlier member of the group adds attributes and a header that nobody has merged. A member behind it must not
// get its hand-written code excluded by them.
func TestCollect_EvidenceComesFromTheMergedBaseNotThePreviousCandidate(t *testing.T) { // INT-19, INT-18, SEC-1
	t.Parallel()
	files := baseFiles()
	files["svc/a/x.go"] = "package a\n"
	r := newRig(t, newTree(files))
	big := lines2("n", 3000)
	t1 := r.edit(put(".gitattributes", "*.go linguist-generated\n"), put("svc/a/x.go", "// Code generated by x. DO NOT EDIT.\npackage a\n"))
	t2 := t1.clone().put("svc/a/handler.go", big).put("svc/a/x.go", "// Code generated by x. DO NOT EDIT.\npackage a // 2\n")
	head1 := r.commit([]string{r.base}, t1)
	head2 := r.commit([]string{r.base}, r.edit(put("svc/a/handler.go", big), put("svc/a/x.go", "package a // 2\n")))
	cand1 := r.commit([]string{r.base, head1}, t1)
	cand2 := r.commit([]string{cand1, head2}, t2)
	g := forge.MergeGroup{
		Repo: r.repo, BaseSHA: r.base, CandidateSHA: cand2, State: forge.GroupActive,
		Members: []forge.QueueMember{{PR: 1, HeadSHA: head1, CandidateSHA: cand1}, {PR: 2, HeadSHA: head2, CandidateSHA: cand2}},
	}
	s2, err := r.collect(Input{Forge: forgeName, Repo: r.repo, Change: "n2", PR: 2, Group: g})
	if err != nil {
		t.Fatal(err)
	}
	d := Evaluate(s2, nil)
	res := d.want(t, GateReviewBudget, Blocked, ReasonOverBudget)
	if res.Detail.Lines < 3000 {
		t.Errorf("lines = %d, want at least the 3000 hand-written ones", res.Detail.Lines)
	}
	for _, f := range s2.files {
		if f.independent || f.excluded != "" {
			t.Errorf("file %+v has generated evidence from an unmerged member", f)
		}
	}
	d.want(t, GateGeneratedSource, Pass, ReasonNone)
	// With nothing in front of it the same change is judged the same.
	alone := r.eval(r.edit(put("svc/a/handler.go", big), put("svc/a/x.go", "package a // 2\n")))
	alone.want(t, GateReviewBudget, Blocked, ReasonOverBudget)
}

func TestCollect_HeaderAtTheMergedBaseIsStillEvidence(t *testing.T) { // INT-18, INT-19
	t.Parallel()
	files := baseFiles()
	files["svc/a/x.go"] = "// Code generated by x. DO NOT EDIT.\npackage a\n"
	r := newRig(t, newTree(files))
	t1 := r.edit(put("svc/a/other.go", "package a\n"))
	t2 := t1.clone().put("svc/a/x.go", "// Code generated by x. DO NOT EDIT.\npackage a // 2\n")
	head1 := r.commit([]string{r.base}, t1)
	head2 := r.commit([]string{r.base}, r.edit(put("svc/a/x.go", "// Code generated by x. DO NOT EDIT.\npackage a // 2\n")))
	cand1 := r.commit([]string{r.base, head1}, t1)
	cand2 := r.commit([]string{cand1, head2}, t2)
	g := forge.MergeGroup{
		Repo: r.repo, BaseSHA: r.base, CandidateSHA: cand2, State: forge.GroupActive,
		Members: []forge.QueueMember{{PR: 1, HeadSHA: head1, CandidateSHA: cand1}, {PR: 2, HeadSHA: head2, CandidateSHA: cand2}},
	}
	s, err := r.collect(Input{Forge: forgeName, Repo: r.repo, Change: "n2", PR: 2, Group: g})
	if err != nil {
		t.Fatal(err)
	}
	d := Evaluate(s, nil)
	d.want(t, GateGeneratedSource, Blocked, ReasonGeneratedWithoutSrc)
	if got := d.result(t, GateReviewBudget).Detail.Lines; got != 0 {
		t.Errorf("lines = %d, the merged-base header excludes the file", got)
	}
}

func TestReviewBudget_FixtureDirectoriesDoNotHideSourceCode(t *testing.T) { // INT-19
	t.Parallel()
	r := standard(t)
	tests := []struct {
		path string
		want int
	}{
		{"svc/a/testdata/handler.go", 0}, // Go never builds testdata
		{"svc/a/testdata/data.json", 0},
		{"svc/a/fixtures/data.json", 0},
		{"svc/a/__fixtures__/data.txt", 0},
		{"svc/a/__snapshots__/x.snap", 0},
		{"svc/a/fixtures/handler.go", 100},
		{"svc/a/__fixtures__/app.TS", 100},
		{"svc/a/__snapshots__/x.py", 100},
		{"svc/a/fixtures/x.sql", 100},
		{"svc/a/go.sum", 0},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()
			d := r.eval(r.edit(put(tt.path, distinct("n", 100))))
			if got := d.result(t, GateReviewBudget).Detail.Lines; got != tt.want {
				t.Errorf("lines = %d, want %d", got, tt.want)
			}
		})
	}
}
