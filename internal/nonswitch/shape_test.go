// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch_test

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
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/shape"
)

const (
	shapeNode = "PR_node_7"
	shapeHead = "a4ac7e7ccc7544f12d78ba75fd84289a903511f3"
	shapeHdr  = "apiVersion: factory/v1alpha1\nkind: Contract\n"
)

// shapeSnapshot collects a one-member merge group in which the PR changes (or adds) the given files.
func shapeSnapshot(t *testing.T, changed map[string]string) *shape.Snapshot {
	t.Helper()
	ctx := t.Context()
	fg := fake.New(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	rp, err := fg.AddRepo(ctx, "app", false)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		".factory.yaml": shapeHdr + "paths:\n  writable: ['**']\n",
		"CODEOWNERS":    "* @carol\n",
		"README.md":     "hello\n",
	}
	entries := func(extra map[string]string) []gittree.Entry {
		var out []gittree.Entry
		for _, m := range []map[string]string{files, extra} {
			for p, c := range m {
				out = append(out, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(c)})
			}
		}
		// A later entry for the same path wins in the changed tree.
		seen := map[string]int{}
		var uniq []gittree.Entry
		for _, e := range out {
			if i, ok := seen[e.Path]; ok {
				uniq[i] = e
				continue
			}
			seen[e.Path] = len(uniq)
			uniq = append(uniq, e)
		}
		return uniq
	}
	base, err := fg.CommitTree(ctx, rp, nil, "baseline", entries(nil))
	if err != nil {
		t.Fatal(err)
	}
	parser, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	fsys, err := fg.Tree(ctx, rp, base)
	if err != nil {
		t.Fatal(err)
	}
	set, err := contract.Load(ctx, fsys, parser, base)
	if err != nil {
		t.Fatal(err)
	}
	g := func(check string) contract.Gate {
		return contract.Gate{
			Name:      check,
			GateRef:   contract.GateRef{ProducerID: "github-app:1", WorkflowID: "900", WorkflowRevision: shapeHead, CheckID: check},
			Mandatory: true,
		}
	}
	pol, err := contract.Compile(set, contract.Baseline{
		Verify: []contract.Gate{g("secret-scan")}, Union: []contract.Gate{g("smoke")},
		Reviewers: []string{"pr-reviewer", "security-reviewer"}, SecurityReviewer: "security-reviewer", PRReviewer: "pr-reviewer",
		Protected:       []string{".github/workflows/**", ".github/actions/**", ".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"},
		InstallRevision: strings.Repeat("e", 40),
	}, contract.Defaults{SwitchStaleDays: 45, SwitchAbandonedDays: 90, ReviewBudgetLines: 400, TrainCadenceMinutes: 1440})
	if err != nil {
		t.Fatal(err)
	}
	owners, err := codeowners.Load(ctx, fg, rp, base)
	if err != nil {
		t.Fatal(err)
	}
	head, err := fg.CommitTree(ctx, rp, []string{base}, "head", entries(changed))
	if err != nil {
		t.Fatal(err)
	}
	cand, err := fg.CommitTree(ctx, rp, []string{base, head}, "candidate", entries(changed))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := shape.Collect(ctx, fg, shape.Input{
		Forge: "fake", Repo: rp, Change: shapeNode, PR: 7,
		Group: forge.MergeGroup{
			Repo: rp, BaseSHA: base, CandidateSHA: cand,
			Members: []forge.QueueMember{{PR: 7, HeadSHA: head, CandidateSHA: cand}}, State: forge.GroupActive,
		},
	}, shape.Trusted{Policy: pol, Owners: owners})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return snap
}

func TestDeclaration_IsolationRejectedByShape(t *testing.T) { // INT-18
	t.Parallel()
	decl := &nonswitch.Declaration{
		Change: "change-7", PR: 7, Category: nonswitch.CategorySchema, Rationale: "adds a column",
		Paths: []string{"db/migrations/**"}, Effects: []string{"orders gains a column"},
		Callers: []string{"svc-a"}, RolloutOrder: []string{"svc-a"},
		Recovery: nonswitch.Recovery{Kind: nonswitch.RecoveryRollback, Steps: []string{"drop the column"}},
	}
	item := &shape.PlanItem{Change: shapeNode, PR: 7, Revision: "plan-1", NonSwitchable: decl.Isolation()}
	t.Run("inside the patterns", func(t *testing.T) {
		t.Parallel()
		d := shape.Evaluate(shapeSnapshot(t, map[string]string{"db/migrations/001.sql": "alter table a;\n"}), item)
		res := shapeResult(t, d, shape.GateNonSwitchable)
		if res.Disposition != shape.Pass || res.Reason != shape.ReasonNone {
			t.Errorf("result = %+v, want pass", res)
		}
	})
	t.Run("outside the patterns", func(t *testing.T) {
		t.Parallel()
		d := shape.Evaluate(shapeSnapshot(t, map[string]string{"db/migrations/001.sql": "alter table a;\n", "svc/main.go": "package a\n"}), item)
		res := shapeResult(t, d, shape.GateNonSwitchable)
		if res.Disposition != shape.Blocked || res.Reason != shape.ReasonNotIsolated || !slices.Equal(res.Paths, []string{"svc/main.go"}) {
			t.Errorf("result = %+v, want blocked not-isolated for svc/main.go", res)
		}
	})
}

func shapeResult(t *testing.T, d shape.Decision, id string) shape.Result {
	t.Helper()
	for i := range d.Results {
		if d.Results[i].GateID == id {
			return d.Results[i]
		}
	}
	t.Fatalf("no result for %s in %+v", id, d.Results)
	return shape.Result{}
}
