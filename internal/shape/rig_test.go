// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

const (
	forgeName  = "fake"
	changeNode = "PR_node_1"
	wfRevision = "a4ac7e7ccc7544f12d78ba75fd84289a903511f3"
)

var installRev = strings.Repeat("e", 40)

// tree is a mutable set of tree entries for building commits.
type tree struct{ m map[string]gittree.Entry }

func newTree(files map[string]string) *tree {
	t := &tree{m: map[string]gittree.Entry{}}
	for p, c := range files {
		t.put(p, c)
	}
	return t
}

func (t *tree) clone() *tree {
	out := &tree{m: map[string]gittree.Entry{}}
	for k, v := range t.m {
		out.m[k] = v
	}
	return out
}

func (t *tree) put(p, content string) *tree {
	t.m[p] = gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(content)}
	return t
}

func (t *tree) exec(p, content string) {
	t.m[p] = gittree.Entry{Path: p, Mode: gittree.ModeExecutable, Data: []byte(content)}
}

func (t *tree) link(p, target string) {
	t.m[p] = gittree.Entry{Path: p, Mode: gittree.ModeSymlink, Data: []byte(target)}
}

func (t *tree) mkdir(p string) *tree {
	t.m[p] = gittree.Entry{Path: p, Mode: gittree.ModeTree}
	return t
}

func (t *tree) gitlink(p string) {
	t.m[p] = gittree.Entry{Path: p, Mode: gittree.ModeGitlink, SHA: strings.Repeat("1", 40)}
}

// gitlinkAt sets a gitlink at p recording the given commit SHA.
func (t *tree) gitlinkAt(p, sha string) {
	t.m[p] = gittree.Entry{Path: p, Mode: gittree.ModeGitlink, SHA: sha}
}

// rm removes p and everything below it.
func (t *tree) rm(p string) {
	for k := range t.m {
		if k == p || strings.HasPrefix(k, p+"/") {
			delete(t.m, k)
		}
	}
}

func (t *tree) entries() []gittree.Entry {
	out := make([]gittree.Entry, 0, len(t.m))
	for _, e := range t.m {
		out = append(out, e)
	}
	return out
}

const contractHead = "apiVersion: factory/v1alpha1\nkind: Contract\n"

// rootContract is writable everywhere except api (read-only) and deploy (forbidden), and treats gen/ as generated.
const rootContract = contractHead + "paths:\n  writable: ['**']\n  readOnly: ['api/**']\n  forbidden: ['deploy/**']\n  generated: ['gen/**']\n"

// baseFiles is the baseline tree every scenario starts from.
func baseFiles() map[string]string {
	return map[string]string{
		".factory.yaml":        rootContract,
		"svc/a/.factory.yaml":  contractHead + "paths:\n  writable: ['**']\n",
		"svc/b/.factory.yaml":  contractHead + "paths:\n  writable: ['**']\noverrides:\n  reviewBudgetLines: 50\n",
		"svc/c/.factory.yaml":  contractHead + "paths:\n  writable: ['**']\n",
		"CODEOWNERS":           "* @carol\n/svc/a/ @alice\n/svc/b/ @alice\n/api/billing/ @bob\n/api/open/\n/api/mail/ dev@example.com\n",
		"README.md":            "hello\n",
		"svc/a/main.go":        "package a\n",
		"svc/b/main.go":        "package b\n",
		"svc/c/main.go":        "package c\n",
		"api/billing/spec.yml": "openapi: 3\n",
		"api/open/spec.yml":    "openapi: 3\n",
		"api/mail/spec.yml":    "openapi: 3\n",
		"api/other/spec.yml":   "openapi: 3\n",
	}
}

func baseline() contract.Baseline {
	g := func(check string) contract.Gate {
		return contract.Gate{
			Name:      check,
			GateRef:   contract.GateRef{ProducerID: "github-app:1", WorkflowID: "900", WorkflowRevision: wfRevision, CheckID: check},
			Mandatory: true,
		}
	}
	return contract.Baseline{
		Verify: []contract.Gate{g("secret-scan")}, Union: []contract.Gate{g("smoke")},
		Reviewers: []string{"pr-reviewer", "security-reviewer"}, SecurityReviewer: "security-reviewer", PRReviewer: "pr-reviewer",
		Protected:       []string{".github/workflows/**", ".github/actions/**", ".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"},
		InstallRevision: installRev,
	}
}

func defaults() contract.Defaults {
	return contract.Defaults{SwitchStaleDays: 45, SwitchAbandonedDays: 90, ReviewBudgetLines: 400, TrainCadenceMinutes: 1440}
}

// rig is a fake forge with a baseline commit that is also the active policy revision.
type rig struct {
	t       *testing.T
	fg      *fake.Forge
	repo    forge.RepoID
	base    string
	baseTre *tree
	trusted Trusted
}

func newRig(t *testing.T, baseTree *tree) *rig { t.Helper(); return newRigAt(t, baseTree, "baseline") }

// newRigAt is newRig with the baseline commit message given: the fake derives a commit's ID from it, so another
// message gives another baseline (and policy) revision.
func newRigAt(t *testing.T, baseTree *tree, message string) *rig {
	t.Helper()
	ctx := t.Context()
	fg := fake.New(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	repo, err := fg.AddRepo(ctx, "app", false)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, fg: fg, repo: repo, baseTre: baseTree}
	r.base, err = fg.CommitTree(ctx, repo, nil, message, baseTree.entries())
	if err != nil {
		t.Fatal(err)
	}
	parser, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	fsys, err := fg.Tree(ctx, repo, r.base)
	if err != nil {
		t.Fatal(err)
	}
	set, err := contract.Load(ctx, fsys, parser, r.base)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := contract.Compile(set, baseline(), defaults())
	if err != nil {
		t.Fatal(err)
	}
	owners, err := codeowners.Load(ctx, fg, repo, r.base)
	if err != nil {
		t.Fatal(err)
	}
	r.trusted = Trusted{Policy: pol, Owners: owners}
	return r
}

func standard(t *testing.T) *rig { t.Helper(); return newTree2(t, baseFiles()) }

func newTree2(t *testing.T, files map[string]string) *rig {
	t.Helper()
	return newRig(t, newTree(files))
}

// retrust recompiles the trusted policy at the baseline commit under another install baseline.
func (r *rig) retrust(b contract.Baseline) {
	r.t.Helper()
	parser, err := contract.NewParser()
	if err != nil {
		r.t.Fatal(err)
	}
	fsys, err := r.fg.Tree(r.t.Context(), r.repo, r.base)
	if err != nil {
		r.t.Fatal(err)
	}
	set, err := contract.Load(r.t.Context(), fsys, parser, r.base)
	if err != nil {
		r.t.Fatal(err)
	}
	if r.trusted.Policy, err = contract.Compile(set, b, defaults()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) commit(parents []string, tr *tree) string {
	r.t.Helper()
	sha, err := r.fg.CommitTree(r.t.Context(), r.repo, parents, "c", tr.entries())
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

// change builds a one-member group whose head and candidate both have tree tr, and returns its input.
func (r *rig) change(tr *tree) Input {
	r.t.Helper()
	head := r.commit([]string{r.base}, tr)
	cand := r.commit([]string{r.base, head}, tr)
	return Input{
		Forge: forgeName, Repo: r.repo, Change: changeNode, PR: 7,
		Group: forge.MergeGroup{
			Repo: r.repo, BaseSHA: r.base, CandidateSHA: cand,
			Members: []forge.QueueMember{{PR: 7, HeadSHA: head, CandidateSHA: cand}},
			State:   forge.GroupActive,
		},
	}
}

func (r *rig) edit(mods ...func(*tree)) *tree {
	tr := r.baseTre.clone()
	for _, m := range mods {
		m(tr)
	}
	return tr
}

func (r *rig) collect(in Input) (*Snapshot, error) {
	r.t.Helper()
	return Collect(r.t.Context(), r.fg, in, r.trusted)
}

// snap collects the change with tree tr and fails the test on an error.
func (r *rig) snap(tr *tree) *Snapshot {
	r.t.Helper()
	s, err := r.collect(r.change(tr))
	if err != nil {
		r.t.Fatalf("Collect: %v", err)
	}
	return s
}

// eval collects and evaluates tr without a plan.
func (r *rig) eval(tr *tree) Decision {
	r.t.Helper()
	return Evaluate(r.snap(tr), nil)
}

func put(p, c string) func(*tree)       { return func(t *tree) { t.put(p, c) } }
func rm(p string) func(*tree)           { return func(t *tree) { t.rm(p) } }
func mkdir(p string) func(*tree)        { return func(t *tree) { t.mkdir(p) } }
func link(p, target string) func(*tree) { return func(t *tree) { t.link(p, target) } }

// result returns the result for a gate.
func (d Decision) result(t *testing.T, gate string) Result {
	t.Helper()
	for i := range d.Results {
		if d.Results[i].GateID == gate {
			return d.Results[i]
		}
	}
	t.Fatalf("no result for gate %s in %+v", gate, d.Results)
	return Result{}
}

// want checks a gate's disposition and reason.
func (d Decision) want(t *testing.T, gate string, disp Disposition, reason Reason) Result {
	t.Helper()
	r := d.result(t, gate)
	if r.Disposition != disp || r.Reason != reason {
		t.Errorf("%s = %s/%q, want %s/%q (paths %q)", gate, r.Disposition, r.Reason, disp, reason, r.Paths)
	}
	return r
}

func contains(paths []string, p string) bool { return slices.Contains(paths, p) }
