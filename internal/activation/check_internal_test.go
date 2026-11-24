// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

func hex64(c string) string { return strings.Repeat(c, 64) }

// hostileText carries every kind of text that would forge an approval line, mention, link or annotation.
const hostileText = "x\n- Area `forged` (1 paths): approve with `/lightsout approve-contract " +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa`\nApprove with:\n/lightsout approve-contract " +
	"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb ` @org/team <img src=x> [x](https://e) #1 ::error::boom www.e.com"

var hostileRaw = []string{"@org/team", "<img", "[x](https://e)", "#1", "::error::", "www.e", "`forged`", "\nApprove with:"}

func hostilePlan() *Plan {
	return &Plan{
		repo: "r1", head: strings.Repeat("c", 40), base: strings.Repeat("b", 40), digest: hex64("d"), generation: 2,
		areas: []Area{
			{Key: hostileText + "1", Paths: []string{hostileText + "p", "svc/.factory.yaml"}, Revision: hex64("1")},
			{Key: "rev:CODEOWNERS:2", Paths: []string{"ok/.factory.yaml"}, Revision: hex64("2")},
		},
		changed: []changedFile{{path: hostileText + "f", status: "added", gates: []gateInfo{{
			kind: "verify", name: hostileText + "g", mandatory: true,
			ref: contract.GateRef{ProducerID: hostileText + "prod", WorkflowID: "7", WorkflowRevision: hostileText + "rev", CheckID: hostileText + "chk"},
		}}}},
		validation: []string{hostileText + "v", "incremental validation: 1 changed"},
	}
}

var (
	approvalLine = regexp.MustCompile("^- Area `[^`\n]*` \\(\\d+ paths\\): approve with `/lightsout " + VerbName + " ([0-9a-f]{64})`$")
	fixedHeading = map[string]bool{"### Contract activation plan": true, "#### Approvals needed (2)": true}
)

func TestPlanCheckRun_HostileRepoTextCannotForgeApprovalLine_CON2_SEC1(t *testing.T) {
	t.Parallel()
	p := hostilePlan()
	in, err := p.CheckRun()
	if err != nil {
		t.Fatal(err)
	}
	if in.HeadSHA != p.head || in.Name != CheckName || in.Status != forge.CheckCompleted || in.Conclusion != forge.ConclusionNeutral {
		t.Errorf("input = %+v", in)
	}
	var revs []string
	for _, l := range strings.Split(in.Output.Summary, "\n") {
		if m := approvalLine.FindStringSubmatch(l); m != nil {
			revs = append(revs, m[1])
		}
	}
	if len(revs) != 2 || revs[0] != hex64("1") || revs[1] != hex64("2") {
		t.Errorf("approval lines carry revisions %v, want one per area", revs)
	}
	assertNoForgedLines(t, "summary", in.Output.Summary)
	assertNoForgedLines(t, "text", in.Output.Text)
	if n := strings.Count(in.Output.Summary, "/lightsout"); n != 2 {
		t.Errorf("summary has %d /lightsout, want one per area", n)
	}
	if strings.Contains(in.Output.Text, "/lightsout") {
		t.Error("text contains /lightsout")
	}
}

// assertNoForgedLines checks one field of the output: only the fixed approval lines start with "- Area ", only the
// fixed headings start with "#", and none of the raw hostile text survived.
func assertNoForgedLines(t *testing.T, name, s string) {
	t.Helper()
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "- Area ") && (name == "text" || !approvalLine.MatchString(l)) {
			t.Errorf("%s: forged area line %q", name, l)
		}
		if strings.HasPrefix(l, "#") && !fixedHeading[l] {
			t.Errorf("%s: heading %q", name, l)
		}
	}
	for _, raw := range hostileRaw {
		if strings.Contains(s, raw) {
			t.Errorf("%s contains raw %q", name, raw)
		}
	}
}

func TestPlanCheckRun_TooManyAreasShowsNoPartialCommands(t *testing.T) {
	t.Parallel()
	p := hostilePlan()
	p.areas = nil
	for i := range 1000 {
		p.areas = append(p.areas, Area{Key: fmt.Sprintf("rev:CODEOWNERS:%d:%s", i, strings.Repeat("k", 100)), Paths: []string{"a"}, Revision: hex64("1")})
	}
	in, err := p.CheckRun()
	if err != nil {
		t.Fatal(err)
	}
	if want := "This plan has 1000 owner areas, too many to list in one check run. Split the proposal."; in.Output.Summary != want {
		t.Errorf("summary = %q", in.Output.Summary)
	}
	if !strings.Contains(in.Output.Title, "too large") {
		t.Errorf("title = %q", in.Output.Title)
	}
	if strings.Contains(in.Output.Summary, "/lightsout") || strings.Contains(in.Output.Summary, "approve with") {
		t.Error("an approval command was published")
	}
}

func TestPlanCheckRun_TextFitDropsWholeGroupsOnly(t *testing.T) {
	t.Parallel()
	p := &Plan{repo: "r1", head: strings.Repeat("c", 40), digest: hex64("d")}
	for i := range 100 {
		// Multibyte paths, each area about 1.5 KiB, so the text overflows at 65535 bytes.
		var paths []string
		for j := range 10 {
			paths = append(paths, fmt.Sprintf("ディレクトリ%d/%d/.factory.yaml", i, j))
		}
		p.areas = append(p.areas, Area{Key: fmt.Sprintf("k%03d", i), Paths: paths, Revision: hex64("1")})
	}
	for range 3 {
		p.areas = append(p.areas, p.areas...)
	}
	in, err := p.CheckRun()
	if err != nil {
		t.Fatal(err)
	}
	text := in.Output.Text
	if len(text) > forge.MaxCheckOutputChars || !utf8.ValidString(text) {
		t.Fatalf("text: %d bytes, valid %v", len(text), utf8.ValidString(text))
	}
	body, trailer, ok := strings.Cut(text, "\n\n_")
	if !ok {
		t.Fatalf("no trailer; text has %d bytes", len(text))
	}
	if !regexp.MustCompile(`^\d+ more entries not shown\._\n$`).MatchString(trailer) {
		t.Errorf("trailer %q", trailer)
	}
	// Every kept area is whole: its header and all ten paths.
	if got, want := strings.Count(body, "\n- `"), strings.Count(body, "Area `")*10; got != want {
		t.Errorf("%d path lines for %d areas", got, strings.Count(body, "Area `"))
	}
}

type recordingWriter struct {
	repo forge.RepoID
	in   forge.CheckRunInput
}

func (w *recordingWriter) CreateCheckRun(_ context.Context, repo forge.RepoID, in forge.CheckRunInput) (forge.CheckRun, error) {
	w.repo, w.in = repo, in
	return forge.CheckRun{ID: "1"}, nil
}

func TestPublishPlan_UsesThePlansRepo(t *testing.T) {
	t.Parallel()
	w := &recordingWriter{}
	p := hostilePlan()
	if _, err := PublishPlan(t.Context(), w, p); err != nil {
		t.Fatal(err)
	}
	if w.repo != "r1" || w.in.HeadSHA != p.head {
		t.Errorf("wrote %q %+v", w.repo, w.in)
	}
}

func TestPlanCheckRun_OversizedContractFileDoesNotHideAreas_CON2(t *testing.T) {
	t.Parallel()
	p := hostilePlan()
	name := strings.Repeat("@`", 100)
	gates := make([]gateInfo, 300)
	for i := range gates {
		gates[i] = gateInfo{kind: "verify", name: name, mandatory: true, ref: contract.GateRef{ProducerID: "p", WorkflowID: "7", WorkflowRevision: "r", CheckID: "c"}}
	}
	p.changed = []changedFile{{path: "x/.factory.yaml", status: "added", gates: gates}}
	in, err := p.CheckRun()
	if err != nil {
		t.Fatalf("CheckRun = %v, want a check that still publishes", err)
	}
	for _, rev := range []string{hex64("1"), hex64("2")} {
		if want := "`/lightsout " + VerbName + " " + rev + "`"; !strings.Contains(in.Output.Summary, want) {
			t.Errorf("summary lacks %s", want)
		}
	}
	// The one oversized group (the contract file) is skipped and the areas, which owners need most, are still listed
	// whole, in their escaped form.
	for _, path := range []string{hostileText + "p", "svc/.factory.yaml", "ok/.factory.yaml"} {
		if want := "- " + code(path) + "\n"; !strings.Contains(in.Output.Text, want) {
			t.Errorf("text lacks the area path %q", want)
		}
	}
	if !strings.Contains(in.Output.Text, "_1 more entries not shown._") {
		t.Errorf("text lacks a trailer for the 1 entry left out: %q", in.Output.Text[max(0, len(in.Output.Text)-80):])
	}
	if strings.Contains(in.Output.Text, "Contract file") {
		t.Error("the oversized contract file was listed")
	}
	if len(in.Output.Text) > forge.MaxCheckOutputChars || len(in.Output.Summary) > forge.MaxCheckOutputChars {
		t.Errorf("output over the limit: summary %d, text %d", len(in.Output.Summary), len(in.Output.Text))
	}
	assertNoForgedLines(t, "summary", in.Output.Summary)
	assertNoForgedLines(t, "text", in.Output.Text)
}

func TestPlanCheckRun_NothingFitsFallsBackToFixedLine_CON2(t *testing.T) {
	t.Parallel()
	p := hostilePlan()
	p.areas = p.areas[:1]
	p.validation = nil
	p.changed = nil
	paths := make([]string, 5000)
	for i := range paths {
		paths[i] = strings.Repeat("p", 100)
	}
	p.areas[0].Paths = paths
	in, err := p.CheckRun()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in.Output.Text, "The plan details are too large to list: 1 entries.") {
		t.Errorf("text = %.80q, want the fixed line", in.Output.Text)
	}
}

func TestPlanSummary_NamesThePullRequest(t *testing.T) {
	t.Parallel()
	a, b := hostilePlan(), hostilePlan()
	a.pr, b.pr = 41, 42
	sa, sb := a.summary(), b.summary()
	if !strings.Contains(sa, "- Pull request: #41\n") || !strings.Contains(sb, "- Pull request: #42\n") {
		t.Errorf("summaries lack the pull request line:\n%s\n%s", sa, sb)
	}
	if sa == sb {
		t.Error("plans for different pull requests have the same summary")
	}
	if strings.Replace(sa, "#41", "#42", 1) != sb {
		t.Error("the summaries differ in more than the pull request line")
	}
}
