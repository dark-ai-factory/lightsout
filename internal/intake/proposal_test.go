// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/store"
)

func (r *rig) proposalComment(i forge.Issue) string {
	r.t.Helper()
	cs := r.factoryComments(i)
	for k := range cs {
		if c := &cs[k]; strings.Contains(c.Body, "classification proposal") || strings.Contains(c.Body, "split proposal") {
			return c.Body
		}
	}
	r.t.Fatalf("no proposal comment among %d factory comments", len(r.factoryComments(i)))
	return ""
}

func TestIntake_SubmitOutOfOrder(t *testing.T) { // INT-1
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	keyA := r.key(i)
	r.say(i, r.alice, "more detail: it should be blue")
	keyB := r.key(i)
	if keyA == keyB || keyA == "" {
		t.Fatalf("keys A %q, B %q: want two distinct requests", keyA, keyB)
	}
	draft := func(key string) intake.Draft {
		d := ideaDraft(r, i, "svc/src/a.go")
		d.RequestKey = key
		return d
	}
	// A answers an older request.
	if _, err := r.svc.Submit(t.Context(), draft(keyA)); !errors.Is(err, intake.ErrStaleDraft) {
		t.Fatalf("A (first) = %v, want ErrStaleDraft", err)
	}
	rev, err := r.svc.Submit(t.Context(), draft(keyB))
	if err != nil || rev == "" {
		t.Fatalf("B = %q, %v", rev, err)
	}
	for _, k := range []string{keyA, keyB} {
		if _, err = r.svc.Submit(t.Context(), draft(k)); !errors.Is(err, intake.ErrStaleDraft) {
			t.Errorf("a repeat with key %q = %v, want ErrStaleDraft", k, err)
		}
	}
	r.settleAll(i)
	_, st := r.mustRow(i)
	if st.State != "proposed" || st.Seq != 1 || st.Proposal == nil || st.Proposal.Revision != rev {
		t.Errorf("state = %+v", st)
	}
	n := 0
	cs := r.factoryComments(i)
	for k := range cs {
		if c := &cs[k]; strings.Contains(c.Body, "classification proposal") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d proposals were published, want one", n)
	}
	// An unknown issue is stale too.
	d := draft(keyB)
	d.NodeID = "I_nope"
	if _, err = r.svc.Submit(t.Context(), d); !errors.Is(err, intake.ErrStaleDraft) {
		t.Errorf("unknown issue = %v", err)
	}
}

func TestIntake_ProposalListsPathsAndRelatedIssues(t *testing.T) { // INT-2
	t.Parallel()
	r := newRig(t)
	dup := r.open(r.bob, "same idea", "dup")
	main, err := r.fg.ResolveRef(t.Context(), r.repo, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	if err = r.fg.SetRef(t.Context(), r.repo, "refs/heads/feature", main); err != nil {
		t.Fatal(err)
	}
	pr, err := r.fg.AddPullRequest(t.Context(), r.repo, r.bob, r.repo, "feature", "main")
	if err != nil {
		t.Fatal(err)
	}
	i := r.opened(r.alice, "Add a widget", "please")
	d := ideaDraft(r, i, "svc/src/b.go", "svc/src/a.go", "svc/docs/guide.md")
	d.Summary = "Add a @mallory widget <script>alert(1)</script> [click](http://evil.example) www.evil.example # not a heading"
	d.Related = []intake.RelatedRef{{Number: dup.Number, Relation: intake.RelationDuplicate}, {Number: pr.Number, Relation: intake.RelationConflict}}
	rev, err := r.svc.Submit(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	body := r.proposalComment(i)
	for _, want := range []string{
		"`svc/src/a.go`", "`svc/src/b.go`", "`svc/docs/guide.md`", "/lightsout confirm-classification " + rev,
		"#" + strconv.Itoa(dup.Number) + " (duplicate)", "#" + strconv.Itoa(pr.Number) + " (conflict, pull request)", "feature",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the proposal lacks %q:\n%s", want, body)
		}
	}
	for _, bad := range []string{"@mallory", "<script>", "](http://evil", "www.evil", "\n# not"} {
		if strings.Contains(body, bad) {
			t.Errorf("the proposal carries unescaped %q:\n%s", bad, body)
		}
	}
	_, st := r.mustRow(i)
	if !slices.Equal(st.Proposal.Paths, []string{"svc/docs/guide.md", "svc/src/a.go", "svc/src/b.go"}) {
		t.Errorf("paths = %v", st.Proposal.Paths)
	}
}

// longPaths returns n distinct paths of exactly size bytes under svc/src, built of segments of at most 255 bytes, so
// each passes pathglob.ValidatePath.
func longPaths(t *testing.T, n, size int) []string {
	t.Helper()
	out := make([]string, 0, n)
	for k := range n {
		// The segments hold size-8 bytes less one slash between each pair: find how many segments that takes.
		rest := size - len("svc/src/")
		segs := 1
		for rest-(segs-1) > 255*segs {
			segs++
		}
		chars := rest - (segs - 1)
		var b strings.Builder
		b.WriteString("svc/src/")
		for s := range segs {
			if s > 0 {
				b.WriteByte('/')
			}
			w := min(255, chars)
			chars -= w
			seg := strings.Repeat("x", w)
			if s == 0 {
				seg = fmt.Sprintf("%04d", k) + seg[4:] // distinct paths
			}
			b.WriteString(seg)
		}
		p := b.String()
		if len(p) != size || pathglob.ValidatePath(p) != nil {
			t.Fatalf("path of %d bytes (want %d) valid=%v", len(p), size, pathglob.ValidatePath(p))
		}
		out = append(out, p)
	}
	return out
}

func TestSubmit_RejectsInvalidDraft(t *testing.T) { // INT-2, SEC-1
	t.Parallel()
	const sentinel = "SENTINEL-untrusted-text"
	long := func(n int) string { return strings.Repeat("x", n) }
	manyPaths := func(n, size int) []string {
		var out []string
		for k := range n {
			out = append(out, fmt.Sprintf("svc/src/%s%03d", long(size), k))
		}
		return out
	}
	child := func(title string) intake.ChildDraft {
		return intake.ChildDraft{Title: title, Summary: "s", AffectedPaths: []string{"svc/src/c.go"}}
	}
	split := func(d *intake.Draft, children ...intake.ChildDraft) {
		d.Kind, d.AffectedPaths, d.Children = intake.DraftSplit, nil, children
	}
	tests := []struct {
		name string
		mod  func(d *intake.Draft, r *rig, i forge.Issue)
	}{
		{"empty node", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.NodeID = "" }},
		{"a request key with a space", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.RequestKey = "a b" }},
		{"unknown kind", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Kind = "approve" }},
		{"empty summary", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Summary = "" }},
		{"oversized summary", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Summary = sentinel + long(8<<10) }},
		{"invalid UTF-8", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Summary = sentinel + "\xff\xfe" }},
		{"NUL in the summary", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Summary = sentinel + "\x00" }},
		{"unknown type", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Type = "epic" }},
		{"no type", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Type = "" }},
		{"empty paths", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.AffectedPaths = nil }},
		{"201 paths", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.AffectedPaths = manyPaths(201, 3) }},
		{"an absolute path", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.AffectedPaths = []string{sentinel, "/etc/passwd"} }},
		{"a path with dot-dot", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.AffectedPaths = []string{"svc/../x"} }},
		// 110 valid paths of 1200 bytes are 132000 bytes, over maxPathBytes (131072); 109 of them are within it.
		{"too many bytes of paths", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.AffectedPaths = longPaths(t, 110, 1200) }},
		// A confirmable proposal shows every field in full (INT-2): nothing may be cut by the escape limits.
		{"a path over the shown length", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.AffectedPaths = longPaths(t, 1, 1300) }},
		{"a summary that grows past the limit once escaped", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Summary = "ok" + strings.Repeat("\x01", 5000)
		}},
		{"a split summary over half the limit once escaped", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			split(d, child("a"), child("b"))
			d.Summary = "ok" + strings.Repeat("\x01", 4000)
		}},
		{"a child summary that grows past the limit once escaped", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			c := child("a")
			c.Summary = "ok" + strings.Repeat("\x01", 5000)
			split(d, c, child("b"))
		}},
		{"a child path over the shown length", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			c := child("a")
			c.AffectedPaths = longPaths(t, 1, 1300)
			split(d, c, child("b"))
		}},
		{"a split parent path over the shown length", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			split(d, child("a"), child("b"))
			d.AffectedPaths = longPaths(t, 1, 1300)
		}},
		{"a question that grows past its share once escaped", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Kind, d.Questions = intake.DraftQuestions, []string{"ok" + strings.Repeat("\x01", 5000)}
		}},
		// 100 valid paths of 700 bytes are 70000 bytes: within maxPathBytes, but their comment is over maxCommentBytes.
		{"a rendered comment over the limit", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.AffectedPaths = longPaths(t, 100, 700) }},
		{"an unknown relation", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Related = []intake.RelatedRef{{Number: 1, Relation: "blocks"}}
		}},
		{"related number zero", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Related = []intake.RelatedRef{{Number: 0, Relation: intake.RelationDuplicate}}
		}},
		{"related repeated", func(d *intake.Draft, _ *rig, i forge.Issue) {
			d.Related = []intake.RelatedRef{{Number: i.Number + 1, Relation: "duplicate"}, {Number: i.Number + 1, Relation: "conflict"}}
		}},
		{"21 related", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			for k := range 21 {
				d.Related = append(d.Related, intake.RelatedRef{Number: k + 1, Relation: "duplicate"})
			}
		}},
		{"a related issue that does not exist", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Related = []intake.RelatedRef{{Number: 9999, Relation: "duplicate"}}
		}},
		{"the issue related to itself", func(d *intake.Draft, _ *rig, i forge.Issue) {
			d.Related = []intake.RelatedRef{{Number: i.Number, Relation: "duplicate"}}
		}},
		{"an other repository with a newline", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.OtherRepos = []string{"a\nb"} }},
		{"children on an idea", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Children = []intake.ChildDraft{child("a"), child("b")} }},
		{"questions: none", func(d *intake.Draft, _ *rig, _ forge.Issue) { d.Kind, d.Questions = intake.DraftQuestions, nil }},
		{"questions: 11", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Kind, d.Questions = intake.DraftQuestions, slices.Repeat([]string{"why?"}, 11)
		}},
		{"questions: an empty one", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Kind, d.Questions = intake.DraftQuestions, []string{""}
		}},
		{"refusal: a code that is not ours", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Kind, d.Refusal = intake.DraftRefusal, intake.RefusalDraft{Code: "no-contract", Explanation: "x"}
		}},
		{"refusal: no explanation", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			d.Kind, d.Refusal = intake.DraftRefusal, intake.RefusalDraft{Code: intake.RefusalInfeasible}
		}},
		{"split: one child", func(d *intake.Draft, _ *rig, _ forge.Issue) { split(d, child("a")) }},
		{"split: six children", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			split(d, child("a"), child("b"), child("c"), child("d"), child("e"), child("f"))
		}},
		{"split: an empty title", func(d *intake.Draft, _ *rig, _ forge.Issue) { split(d, child(""), child("b")) }},
		{"split: a title with a newline", func(d *intake.Draft, _ *rig, _ forge.Issue) { split(d, child(sentinel+"\nx"), child("b")) }},
		{"split: a 257-byte title", func(d *intake.Draft, _ *rig, _ forge.Issue) { split(d, child(long(257)), child("b")) }},
		{"split: a child with no paths", func(d *intake.Draft, _ *rig, _ forge.Issue) {
			c := child("a")
			c.AffectedPaths = nil
			split(d, c, child("b"))
		}},
	}
	// The size guards are told apart by what the error names.
	wantText := map[string]string{
		"too many bytes of paths":           "128 KiB of paths",
		"a rendered comment over the limit": "rendered comment",
		"201 paths":                         "number of paths",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i := r.opened(r.alice, "Add a widget", "please")
			d := ideaDraft(r, i, "svc/src/a.go")
			tt.mod(&d, r, i)
			row0, _ := r.mustRow(i)
			heads := r.head(store.ChainDecision).Seq
			_, err := r.svc.Submit(t.Context(), d)
			if !errors.Is(err, intake.ErrInvalidDraft) {
				t.Fatalf("Submit = %v, want ErrInvalidDraft", err)
			}
			if want := wantText[tt.name]; want != "" && !strings.Contains(err.Error(), want) {
				t.Errorf("Submit = %v, want it to name %q (the guard that was meant to fire)", err, want)
			}
			if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(r.logs.String(), "SENTINEL") {
				t.Errorf("untrusted text leaked into the error or the log: %v", err)
			}
			row1, _ := r.mustRow(i)
			if row1.Version != row0.Version || r.head(store.ChainDecision).Seq != heads {
				t.Error("a rejected draft wrote something")
			}
		})
	}
	t.Run("a pull request as a related item is allowed", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		main, err := r.fg.ResolveRef(t.Context(), r.repo, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if err = r.fg.SetRef(t.Context(), r.repo, "refs/heads/f", main); err != nil {
			t.Fatal(err)
		}
		pr, err := r.fg.AddPullRequest(t.Context(), r.repo, r.bob, r.repo, "f", "main")
		if err != nil {
			t.Fatal(err)
		}
		d := ideaDraft(r, i, "svc/src/a.go")
		d.Related = []intake.RelatedRef{{Number: pr.Number, Relation: "conflict"}}
		if _, err = r.svc.Submit(t.Context(), d); err != nil {
			t.Fatalf("Submit = %v", err)
		}
	})
}

func TestSubmit_LongFittingPathRendersInFull(t *testing.T) { // INT-2
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	path := longPaths(t, 1, 1200)[0]
	r.propose(i, path)
	if body := r.proposalComment(i); !strings.Contains(body, "`"+path+"`") {
		t.Errorf("the proposal does not show the 1200-byte path in full:\n%.300s", body)
	}
}

func TestIntake_RefusalReasons(t *testing.T) { //nolint:gocognit // one table of refusal reasons // INT-12
	t.Parallel()
	const (
		uNoContract = "Add or activate a contract"
		uForbidden  = "Avoid these paths"
		uNotWrite   = "grants no write access"
		uMulti      = "one issue per repository"
		uInfeasible = "cannot be built"
	)
	tests := []struct {
		name      string
		mod       func(*rigOpts)
		prep      func(r *rig)
		draft     func(d *intake.Draft)
		want      string // the state
		codes     []string
		text      []string // in the receipt comment
		invalid   bool
		keepNotes []string
	}{
		{name: "no active policy", mod: func(o *rigOpts) { o.noPolicy = true }, want: "refused", codes: []string{"no-contract"}, text: []string{uNoContract}},
		{
			name: "a blocked policy", prep: func(r *rig) { r.pol.setErr(&activation.BlockedError{Reason: activation.ReasonTrustedInvalid}) },
			want: "refused", codes: []string{"no-contract"}, text: []string{uNoContract},
		},
		{
			name: "uncovered", draft: func(d *intake.Draft) { d.AffectedPaths = []string{"README.md"} },
			want: "refused", codes: []string{"no-contract"}, text: []string{uNoContract, "README.md"},
		},
		{
			name: "forbidden", draft: func(d *intake.Draft) { d.AffectedPaths = []string{"svc/locked/x.go"} },
			want: "refused", codes: []string{"forbidden-paths"}, text: []string{uForbidden},
		},
		{
			name: "none", draft: func(d *intake.Draft) { d.AffectedPaths = []string{"svc/other/y.go"} },
			want: "refused", codes: []string{"not-writable"}, text: []string{uNotWrite},
		},
		{
			name: "read-only is allowed", draft: func(d *intake.Draft) { d.AffectedPaths = []string{"svc/api/x.go"} },
			want: "proposed", text: []string{"path owner", "CON-7"},
		},
		{
			name: "protected is allowed", draft: func(d *intake.Draft) { d.AffectedPaths = []string{"CODEOWNERS"} },
			want: "proposed", text: []string{"contract owner", "contract change"},
		},
		{
			name: "several reasons at once", draft: func(d *intake.Draft) { d.AffectedPaths = []string{"README.md", "svc/locked/x.go", "svc/src/ok.go"} },
			want: "refused", codes: []string{"no-contract", "forbidden-paths"}, text: []string{uNoContract, uForbidden},
		},
		{name: "empty paths", draft: func(d *intake.Draft) { d.AffectedPaths = nil }, invalid: true},
		{
			name: "other repositories", draft: func(d *intake.Draft) { d.OtherRepos = []string{"acme/other"} },
			want: "refused", codes: []string{"multi-repo"}, text: []string{uMulti},
		},
		{name: "infeasible", draft: func(d *intake.Draft) {
			*d = intake.Draft{
				NodeID: d.NodeID, RequestKey: d.RequestKey, Kind: intake.DraftRefusal,
				Refusal: intake.RefusalDraft{Code: intake.RefusalInfeasible, Explanation: "needs a <b>time machine</b> @mallory"},
			}
		}, want: "refused", codes: []string{"infeasible"}, text: []string{uInfeasible, "time machine"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, tt.mod)
			i := r.opened(r.alice, "Add a widget", "please")
			if tt.prep != nil {
				tt.prep(r)
			}
			d := ideaDraft(r, i, "svc/src/a.go")
			if tt.draft != nil {
				tt.draft(&d)
			}
			_, err := r.svc.Submit(t.Context(), d)
			if tt.invalid {
				if !errors.Is(err, intake.ErrInvalidDraft) {
					t.Fatalf("Submit = %v, want ErrInvalidDraft", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			r.deliver(i)
			_, st := r.mustRow(i)
			if st.State != tt.want {
				t.Fatalf("state = %s, want %s", st.State, tt.want)
			}
			var codes []string
			if st.Refusal != nil {
				for _, rs := range st.Refusal.Reasons {
					codes = append(codes, rs.Code)
					if rs.Code != "infeasible" && !strings.Contains(rs.Detail, "policy generation") {
						t.Errorf("reason %+v carries no policy generation", rs)
					}
				}
			}
			if !slices.Equal(codes, tt.codes) {
				t.Errorf("codes = %v, want %v", codes, tt.codes)
			}
			var all strings.Builder
			for _, c := range r.factoryComments(i) {
				all.WriteString(c.Body)
			}
			for _, w := range tt.text {
				if !strings.Contains(all.String(), w) {
					t.Errorf("the factory's comments lack %q:\n%s", w, all.String())
				}
			}
			if strings.Contains(all.String(), "<b>") || strings.Contains(all.String(), "@mallory") {
				t.Errorf("unescaped text in:\n%s", all.String())
			}
			if tt.want == "refused" && r.grants() != 0 {
				t.Error("a refusal granted something")
			}
		})
	}
	t.Run("a transient policy error is never a refusal", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		r.pol.setErr(errors.New("forge unavailable"))
		_, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go"))
		if err == nil || errors.Is(err, intake.ErrInvalidDraft) || errors.Is(err, intake.ErrStaleDraft) {
			t.Fatalf("Submit = %v, want a plain error to retry", err)
		}
		if got := r.stateOf(i); got != "refining" {
			t.Errorf("state = %s, want refining", got)
		}
	})
}

// A too-complex path is an unresolvable one, not an allowed one.
func TestIntake_RefusalReasonsTooComplex(t *testing.T) { // INT-12
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	intake.SetForPath(r.svc, func(p *contract.Policy, path string) (contract.PathPolicy, error) {
		if strings.HasSuffix(path, "hard.go") {
			return contract.PathPolicy{}, fmt.Errorf("resolve: %w", contract.ErrTooComplex)
		}
		return p.ForPath(path)
	})
	if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go", "svc/src/hard.go")); err != nil {
		t.Fatal(err)
	}
	_, st := r.mustRow(i)
	if st.State != "refused" || st.Refusal == nil || len(st.Refusal.Reasons) != 1 || st.Refusal.Reasons[0].Code != "paths-unresolvable" ||
		!slices.Equal(st.Refusal.Reasons[0].Paths, []string{"svc/src/hard.go"}) {
		t.Fatalf("state = %+v", st)
	}
}

func TestIntake_NoteSaysHowManyPathsAreNotShown(t *testing.T) { // INT-2, INT-12
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	var paths []string
	for k := range 30 {
		paths = append(paths, fmt.Sprintf("svc/api/p%02d.go", k))
	}
	r.propose(i, paths...)
	body := r.proposalComment(i)
	shown := 0
	for _, p := range paths {
		if strings.Contains(body, "Note: these paths are read-only") && strings.Count(body, p) > 1 { // the list and the note
			shown++
		}
	}
	if shown != 25 {
		t.Errorf("the note names %d paths, want 25", shown)
	}
	if !strings.Contains(body, "(5 more paths not shown)") {
		t.Errorf("the note does not say that 5 more paths are not shown:\n%s", body)
	}
}

// Every path resolves on its own, but Verify resolves the change under one budget for all of them (INT-12).
func TestIntake_RefusalChangeTooComplexTogether(t *testing.T) { // INT-12
	t.Parallel()
	for _, split := range []bool{false, true} {
		name := "idea"
		if split {
			name = "split"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			i := r.opened(r.alice, "Add a widget", "please")
			intake.SetResolve(r.svc, func(p *contract.Policy, paths []string) (*contract.Effective, error) {
				if len(paths) > 1 {
					return nil, fmt.Errorf("resolve change: %w", contract.ErrTooComplex)
				}
				return p.Resolve(paths)
			})
			d := ideaDraft(r, i, "svc/src/a.go", "svc/src/b.go")
			if split {
				d = splitDraft(r, i, "One", "Two")
				d.Children[1].AffectedPaths = []string{"svc/src/b.go", "svc/src/c.go"}
			}
			if _, err := r.svc.Submit(t.Context(), d); err != nil {
				t.Fatal(err)
			}
			_, st := r.mustRow(i)
			want := []string{"svc/src/a.go", "svc/src/b.go"}
			if split {
				want = []string{"svc/src/b.go", "svc/src/c.go"}
			}
			if st.State != "refused" || st.Refusal == nil || len(st.Refusal.Reasons) != 1 || st.Refusal.Reasons[0].Code != "paths-unresolvable" ||
				!slices.Equal(st.Refusal.Reasons[0].Paths, want) {
				t.Fatalf("state = %+v, want refused with paths-unresolvable over %v", st, want)
			}
		})
	}
}

func TestIntake_FeasibilityAcrossPolicyChange(t *testing.T) { // INT-12
	t.Parallel()
	t.Run("a policy change makes the confirm stale", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		r.pol.set(t, 2, svcContract) // the same contract, activated again
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev))
		r.wantDenied("confirm after a policy change", denials, "stale")
		r.drain() // the re-read the denied command asked for
		if got := r.stateOf(i); got != "refining" {
			t.Errorf("state = %s: a proposal with no reasons left goes back to refining on a new generation", got)
		}
	})
	t.Run("a policy change that forbids the paths refuses", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		r.propose(i)
		r.pol.set(t, 2, contractAt{dir: "svc", yaml: "paths:\n  writable: ['src/**']\n  forbidden: ['src/**']\n"})
		r.deliver(i)
		_, st := r.mustRow(i)
		if st.State != "refused" || st.Refusal == nil || st.Refusal.Reasons[0].Code != "forbidden-paths" || st.PolicyGen != 2 {
			t.Fatalf("state = %+v", st)
		}
	})
	t.Run("fixing the policy and an issue event moves refused to refining", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, func(o *rigOpts) { o.noPolicy = true })
		i := r.opened(r.alice, "Add a widget", "please")
		if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/src/a.go")); err != nil {
			t.Fatal(err)
		}
		r.deliver(i)
		if got := r.stateOf(i); got != "refused" {
			t.Fatalf("state = %s", got)
		}
		r.deliver(i) // nothing changed: still refused
		if got := r.stateOf(i); got != "refused" {
			t.Fatalf("state = %s, want refused until the policy changes", got)
		}
		r.pol.set(t, 1, svcContract)
		r.deliver(i)
		if got := r.stateOf(i); got != "refining" {
			t.Fatalf("state = %s, want refining", got)
		}
	})
	t.Run("a transient policy error is never a refusal", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		i := r.opened(r.alice, "Add a widget", "please")
		rev := r.propose(i)
		r.pol.setErr(errors.New("forge unavailable"))
		r.deliver(i)
		if got := r.stateOf(i); got != "proposed" {
			t.Errorf("state = %s, want the proposal untouched by a failed read", got)
		}
		denials := len(r.denialReasons())
		r.say(i, r.alice, confirmText(rev)) // the command cannot read the policy either: it is retried, not denied
		if r.grants() != 0 || len(r.denialReasons()) != denials {
			t.Errorf("grants %d, denials %v", r.grants(), r.denialReasons())
		}
		r.pol.setErr(nil)
		r.clock.Advance(time.Hour)
		r.drain()
		if r.grants() != 1 || r.stateOf(i) != "classified" {
			t.Errorf("after recovery grants %d, state %s", r.grants(), r.stateOf(i))
		}
	})
}

func TestIntake_RefusedReturnsToRefiningOnIdeatorReply(t *testing.T) { // INT-12
	t.Parallel()
	r := newRig(t)
	i := r.opened(r.alice, "Add a widget", "please")
	if _, err := r.svc.Submit(t.Context(), ideaDraft(r, i, "svc/locked/x.go")); err != nil {
		t.Fatal(err)
	}
	r.deliver(i)
	if got := r.stateOf(i); got != "refused" {
		t.Fatalf("state = %s", got)
	}
	calls := r.ref.calls()
	r.say(i, r.bob, "can I help?") // not the ideator
	if got := r.stateOf(i); got != "refused" || r.ref.calls() != calls {
		t.Errorf("another person's comment: state %s, refinements %d -> %d", got, calls, r.ref.calls())
	}
	r.say(i, r.alice, "ok, use svc/src instead")
	_, st := r.mustRow(i)
	if st.State != "refining" || r.ref.calls() != calls+1 || st.Refusal != nil {
		t.Errorf("state = %+v, refinements %d -> %d", st, calls, r.ref.calls())
	}
	if got := r.labels(i); !has(got, "lightsout:intake-refining") || has(got, "lightsout:intake-refused") {
		t.Errorf("labels = %v", got)
	}
}

// recordingForge records whose repository permission is read.
type recordingForge struct {
	intake.Forge
	mu     sync.Mutex
	actors []string
}

func (f *recordingForge) RepoPermission(ctx context.Context, repo forge.RepoID, id string) (forge.Permission, error) {
	f.mu.Lock()
	f.actors = append(f.actors, id)
	f.mu.Unlock()
	return f.Forge.RepoPermission(ctx, repo, id)
}

// Intake never asks who owns a path: the ideator is the issue's author, not a code owner, and confirming needs no
// owner (INT-8). The only access read is the ideator's own, and the policy is read without CODEOWNERS.
func TestIntake_NoOwnerGate(t *testing.T) { // INT-8
	t.Parallel()
	rf := &recordingForge{}
	r := newRig(t, func(o *rigOpts) { o.wrapForge = func(f *fake.Forge) intake.Forge { rf.Forge = f; return rf } })
	i := r.opened(r.alice, "Add a widget", "please")
	// The only owner of the paths would be bob; alice is no owner and still confirms.
	rev := r.propose(i, "svc/src/a.go")
	r.say(i, r.alice, confirmText(rev))
	if r.grants() != 1 || r.stateOf(i) != "classified" {
		t.Fatalf("grants %d, state %s", r.grants(), r.stateOf(i))
	}
	rf.mu.Lock()
	defer rf.mu.Unlock()
	for _, id := range rf.actors {
		if id != r.alice.ID {
			t.Errorf("the permission of %q was read, want only the ideator's", id)
		}
	}
	if len(rf.actors) < 2 {
		t.Errorf("permission reads %v: want one at arrival and one at the grant", rf.actors)
	}
	var _ loop.IssueHandler = r.svc
}

// Deciding a split needs no code owner either: only the ideator's own access is read (INT-8).
func TestIntake_NoOwnerGate_DecideSplit(t *testing.T) { // INT-8
	t.Parallel()
	rf := &recordingForge{}
	r := newRig(t, func(o *rigOpts) { o.wrapForge = func(f *fake.Forge) intake.Forge { rf.Forge = f; return rf } })
	i := r.opened(r.alice, "Two things", "please")
	rev := r.proposeSplit(i, "A", "B")
	r.say(i, r.alice, decideText(rev, 1, 2))
	r.settleAll(i)
	if got := r.stateOf(i); r.grants() != 1 || (got != "splitting" && got != "split") {
		t.Fatalf("grants %d, state %s", r.grants(), got)
	}
	rf.mu.Lock()
	defer rf.mu.Unlock()
	for _, id := range rf.actors {
		if id != r.alice.ID {
			t.Errorf("the permission of %q was read, want only the ideator's", id)
		}
	}
	if len(rf.actors) < 2 {
		t.Errorf("permission reads %v: want one at arrival and one at the grant", rf.actors)
	}
}
