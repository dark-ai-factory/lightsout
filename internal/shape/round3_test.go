// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

// collectorFor builds a collector over the rig's trees for the change with the given tree, and its resolved paths.
func collectorFor(t *testing.T, r *rig, f Forge, tr *tree, paths []string) (*collector, *Snapshot) {
	t.Helper()
	in := r.change(tr)
	c := &collector{
		f: f, repo: r.repo, baseline: r.base, candidate: in.Group.CandidateSHA, evidence: r.base, lim: defaultLimits(),
		trees: map[string]fs.FS{}, attrs: map[string]*attrFile{}, dirs: map[string]map[string][]string{}, segKeys: map[string]string{},
	}
	eff, failure, err := resolve(r.trusted.Policy, paths)
	if err != nil || eff == nil {
		t.Fatalf("resolve: %v, %q", err, failure)
	}
	return c, &Snapshot{eff: eff}
}

func codeownersLoad(t *testing.T, r *rig, repo forge.RepoID) (*codeowners.File, error) {
	t.Helper()
	return codeowners.Load(t.Context(), r.fg, repo, r.base)
}

func TestCollisions_AreLinearAndChargedToTheWorkBudget(t *testing.T) { // SEC-1, CON-7
	t.Parallel()
	r := standard(t)
	const n = 8000
	var paths []string
	tr := r.edit(func(tt *tree) {
		for i := range n {
			p := fmt.Sprintf("api/other/f%d.yml", i)
			paths = append(paths, p)
			tt.put(p, "x\n")
		}
	})
	c, s := collectorFor(t, r, r.fg, tr, paths)
	got, err := c.collisions(t.Context(), s.eff)
	if err != nil || len(got) != 0 {
		t.Fatalf("collisions = %v, %v", got, err)
	}
	// Each name's key is computed once, whatever the number of paths: not once per path and sibling.
	if c.keys > n+200 || c.lookups > n*3*2 {
		t.Errorf("%d key computations and %d lookups for %d paths", c.keys, c.lookups, n)
	}
	if c.work < n*32 {
		t.Errorf("work = %d: the key computations are not charged", c.work)
	}
}

func TestCollisions_HonorCancellation(t *testing.T) { // SEC-1
	t.Parallel()
	r := standard(t)
	const n = 8000
	var paths []string
	tr := r.edit(func(tt *tree) {
		for i := range n {
			p := fmt.Sprintf("api/other/f%d.yml", i)
			paths = append(paths, p)
			tt.put(p, "x\n")
		}
	})
	t.Run("cancelled before", func(t *testing.T) {
		t.Parallel()
		c, s := collectorFor(t, r, r.fg, tr, paths)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := c.collisions(ctx, s.eff); !errors.Is(err, context.Canceled) || c.keys != 0 || c.lookups != 0 {
			t.Errorf("err = %v, %d keys, %d lookups", err, c.keys, c.lookups)
		}
	})
	t.Run("cancelled while listing", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		spy := &spyForge{Forge: r.fg, onRead: func(name string) {
			if len(name) > 4 && name[:4] == "dir:" {
				cancel()
			}
		}}
		c, s := collectorFor(t, r, spy, tr, paths)
		if _, err := c.collisions(ctx, s.eff); !errors.Is(err, context.Canceled) || c.keys > 300 || c.lookups != 0 {
			t.Errorf("err = %v, %d keys, %d lookups: work went on after the cancel", err, c.keys, c.lookups)
		}
	})
	t.Run("a spent work budget is a collision", func(t *testing.T) {
		t.Parallel()
		c, s := collectorFor(t, r, r.fg, tr, paths[:10])
		c.lim.totalWork = 100
		got, err := c.collisions(t.Context(), s.eff)
		if err != nil || len(got) != 10 {
			t.Errorf("collisions = %v, %v; want every path", got, err)
		}
	})
}

func TestCollisions_ListingIsNotChargedToTheReadCap(t *testing.T) { // SEC-1
	t.Parallel()
	r := standard(t)
	paths := []string{"api/billing/spec.yml"}
	c, s := collectorFor(t, r, r.fg, r.edit(put("api/billing/spec.yml", "y\n")), paths)
	c.lim.maxReads = 0
	got, err := c.collisions(t.Context(), s.eff)
	if err != nil || len(got) != 0 || c.reads != 0 {
		t.Errorf("collisions = %v, %v, %d reads: a listing of an in-memory tree costs no API call", got, err, c.reads)
	}
}

func TestCollect_ContractGeneratedFilesDoNotStarveTheReadOfCountedFiles(t *testing.T) { // INT-19, SEC-1
	t.Parallel()
	files := baseFiles()
	for i := range 160 {
		files[fmt.Sprintf("gen/g%d.go", i)] = "package gen\n"
	}
	files["svc/a/hand.go"] = "package a\n"
	r := newRig(t, newTree(files))
	in := r.change(r.edit(func(tt *tree) {
		for i := range 160 {
			tt.put(fmt.Sprintf("gen/g%d.go", i), lines2("regenerated", 100))
		}
		tt.put("svc/a/hand.go", "package a // 2\n")
	}))
	lim := defaultLimits()
	lim.maxReads = 20
	spy := &spyForge{Forge: r.fg}
	s, err := collect(t.Context(), spy, in, r.trusted, lim)
	if err != nil {
		t.Fatal(err)
	}
	d := Evaluate(s, nil)
	res := d.want(t, GateReviewBudget, Pass, ReasonNone)
	if res.Detail.Lines != 2 || res.Detail.Uncertain {
		t.Errorf("detail = %+v, want the one changed line (1 added, 1 deleted) and no uncertainty", res.Detail)
	}
	if n := len(spy.readPaths()); n > 4 {
		t.Errorf("%d reads: header evidence must not be read when a hand-written file makes it moot", n)
	}
}

func TestCollect_HeaderEvidenceForContractFilesIsReadLastWhenItCanMatter(t *testing.T) { // INT-18, INT-19
	t.Parallel()
	hdr := "// Code generated by x. DO NOT EDIT.\n"
	files := baseFiles()
	for i := range 3 {
		files[fmt.Sprintf("gen/g%d.go", i)] = hdr + "package gen\n"
	}
	r := newRig(t, newTree(files))
	d := r.eval(r.edit(func(tt *tree) {
		for i := range 3 {
			tt.put(fmt.Sprintf("gen/g%d.go", i), hdr+"package gen // 2\n")
		}
	}))
	d.want(t, GateGeneratedSource, Blocked, ReasonGeneratedWithoutSrc)
	d.want(t, GateReviewBudget, Pass, ReasonNone)
}

func TestNonSwitchable_UnknownPathsBlock(t *testing.T) { // PIP-9, INT-18
	t.Parallel()
	r := standard(t)
	in := r.change(r.edit(put("README.md", "x\n")))
	s, err := Collect(t.Context(), failing{r.fg, "Compare", fmt.Errorf("big: %w", forge.ErrTooLarge)}, in, r.trusted)
	if err != nil {
		t.Fatal(err)
	}
	plan := &PlanItem{Change: changeNode, PR: 7, Revision: "p", NonSwitchable: &NonSwitchable{Paths: []string{"svc/**"}}}
	Evaluate(s, plan).want(t, GateNonSwitchable, Blocked, ReasonTooComplex)
	if res := Evaluate(s, nil).result(t, GateNonSwitchable); res.Disposition != Pass {
		t.Errorf("a switchable change needs no paths: %+v", res)
	}
}

func TestEvaluate_ZeroValueSnapshotIsInvalid(t *testing.T) { // SEC-10
	t.Parallel()
	r := standard(t)
	good := r.snap(r.edit(put("README.md", "x\n")))
	bad := map[string]*Snapshot{"zero value": {}}
	for name, mod := range map[string]func(*Snapshot){
		"no candidate": func(s *Snapshot) { s.candidate = "" }, "no change": func(s *Snapshot) { s.change = "" },
		"no policy revision": func(s *Snapshot) { s.policyRevision = "" }, "no head": func(s *Snapshot) { s.prHead = "" },
		"no repo": func(s *Snapshot) { s.repo = "" },
	} {
		c := *good
		mod(&c)
		bad[name] = &c
	}
	for name, s := range bad {
		if d := Evaluate(s, nil); d.Disposition != Error || len(d.Reasons) != 1 || d.Reasons[0] != ReasonInvalidInput || len(d.Results) != 0 {
			t.Errorf("%s: decision = %+v, want error/invalid-input", name, d)
		}
	}
	if d := Evaluate(good, nil); d.Disposition != Pass {
		t.Errorf("good snapshot = %s", d.Disposition)
	}
}

func TestCollect_RefusesOwnersOfAnotherRepository(t *testing.T) { // SEC-10
	t.Parallel()
	r := standard(t)
	fork, err := r.fg.ForkRepo(t.Context(), r.repo, "fork")
	if err != nil {
		t.Fatal(err)
	}
	owners, err := codeownersLoad(t, r, fork)
	if err != nil {
		t.Fatal(err)
	}
	tr := r.trusted
	tr.Owners = owners
	if owners.Revision() != r.trusted.Policy.Revision() {
		t.Fatalf("owners at %s, policy at %s: the test needs the same SHA", owners.Revision(), r.trusted.Policy.Revision())
	}
	if _, err := Collect(t.Context(), r.fg, r.change(r.edit(put("README.md", "x\n"))), tr); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("err = %v, want ErrInvalidInput", err)
	}
}

// ---- permanent repository shapes are policy outcomes ----

func TestCollect_FileAndDirectorySwapsAreNotErrors(t *testing.T) { // CON-7
	t.Parallel()
	files := baseFiles()
	files["api/zz"] = "a file\n"
	r := newRig(t, newTree(files))
	t.Run("a read-only file replaced by a directory", func(t *testing.T) {
		t.Parallel()
		d := r.eval(r.edit(rm("api/zz"), put("api/zz/spec.yml", "x\n")))
		d.want(t, GatePathAccess, NeedsAuthorization, ReasonPathException)
	})
	t.Run("a read-only directory replaced by a file", func(t *testing.T) {
		t.Parallel()
		d := r.eval(r.edit(rm("api/other"), put("api/other", "now a file\n")))
		d.want(t, GatePathAccess, NeedsAuthorization, ReasonPathException)
	})
}

func TestCollect_InvalidTrackedNamesArePolicyOutcomes(t *testing.T) { // SEC-1
	t.Parallel()
	for _, op := range []string{"Compare", "Commits", "Tree"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			r := standard(t)
			in := r.change(r.edit(put("README.md", "x\n")))
			s, err := Collect(t.Context(), failing{r.fg, op, fmt.Errorf("tree: %w", gittree.ErrInvalidEntry)}, in, r.trusted)
			if err != nil {
				t.Fatalf("Collect: %v, want a snapshot that blocks", err)
			}
			d := Evaluate(s, nil)
			d.want(t, GatePathAccess, Blocked, ReasonInvalidPath)
			d.want(t, GateReviewBudget, Blocked, ReasonBudgetUnknown)
		})
	}
}

// ---- binary and fixture content ----

func TestReviewBudget_FixturesAreDataOnly(t *testing.T) { // INT-19
	t.Parallel()
	r := standard(t)
	for p, want := range map[string]int{
		"svc/a/fixtures/helper.mts": 100, "svc/a/testdata/helper.py": 100, "svc/a/fixtures/run": 100,
		"svc/a/testdata/run": 100, "svc/a/testdata/x.go": 0, "svc/a/fixtures/x.json": 0, "svc/a/testdata/x.golden": 0,
		"svc/a/__snapshots__/x.snap": 0, "svc/a/fixtures/x.go": 100,
	} {
		if got := r.eval(r.edit(put(p, distinct("n", 100)))).result(t, GateReviewBudget).Detail.Lines; got != want {
			t.Errorf("%s: lines = %d, want %d", p, got, want)
		}
	}
}

func TestHasBinaryMagic(t *testing.T) { // INT-19
	t.Parallel()
	yes := [][]byte{
		{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0},
		{0xff, 0xd8, 0xff, 0xe0},
		[]byte("GIF89a..."), []byte("RIFF\x00\x00\x00\x00WEBPVP8 "),
		{0, 0, 1, 0, 1},
		[]byte("%PDF-1.7"),
		{'P', 'K', 3, 4, 0},
		{0x1f, 0x8b, 8},
		[]byte("BZh9"),
		{0xfd, '7', 'z', 'X', 'Z', 0},
		{0x28, 0xb5, 0x2f, 0xfd},
		{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c},
		{0, 'a', 's', 'm', 1},
		{0x7f, 'E', 'L', 'F', 2},
		{0xfe, 0xed, 0xfa, 0xcf},
		{0xcf, 0xfa, 0xed, 0xfe},
		{0xca, 0xfe, 0xba, 0xbe},
		[]byte("wOFF"), []byte("wOF2"), []byte("OTTO"),
		{0, 1, 0, 0, 0},
		[]byte("SQLite format 3\x00"), []byte("MZ\x90\x00\x03"),
	}
	for _, b := range yes {
		if !hasBinaryMagic(b) {
			t.Errorf("hasBinaryMagic(%q) = false", b)
		}
	}
	for _, b := range [][]byte{[]byte("#!/bin/sh\n"), []byte("package a\n"), []byte("MZ is a name\n"), []byte("RIFF is text"), {}, []byte("PK\x03")} {
		if hasBinaryMagic(b) {
			t.Errorf("hasBinaryMagic(%q) = true", b)
		}
	}
}
