// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func cadence(minutes int) string { return fmt.Sprintf("union:\n  cadenceMinutes: %d\n", minutes) }

func TestTrainCadence_RootOverrides(t *testing.T) { // PIP-11
	t.Parallel()
	p := mustCompile(t, tc{"", writableAll + cadence(120)})
	got := p.TrainCadence()
	if got.Value != 2*time.Hour || got.Source != ".factory.yaml" {
		t.Errorf("TrainCadence = %+v, want 2h from the root file", got)
	}
}

func TestTrainCadence_NonRootRejected(t *testing.T) { // PIP-11
	t.Parallel()
	_, err := compileSet(t, tc{"", writableAll}, tc{"svc", cadence(60)})
	if err == nil {
		t.Fatal("compiled a child contract that sets union.cadenceMinutes")
	}
	ps := problemsFrom(t, err)
	if !hasProblem(ps, CodeRootOnly, "/union/cadenceMinutes") {
		t.Errorf("problems = %v, want a root-only problem", ps)
	}
	if ps[0].Message != "union.cadenceMinutes is only allowed in the root contract" {
		t.Errorf("message = %q", ps[0].Message)
	}
}

func TestTrainCadence_InstallDefault(t *testing.T) { // PIP-11
	t.Parallel()
	p := mustCompile(t, tc{"", writableAll}, tc{"svc", writableAll})
	got := p.TrainCadence()
	if got.Value != 24*time.Hour || got.Source != SourceInstallDefault {
		t.Errorf("TrainCadence = %+v, want 24h from the install default", got)
	}
}

func TestTrainCadence_Bounds(t *testing.T) { // PIP-11
	t.Parallel()
	parser := newParser(t)
	for _, m := range []int{29, 10081, 0, -1} {
		if _, err := parser.Parse("", []byte(head+writableAll+cadence(m))); err == nil {
			t.Errorf("cadenceMinutes %d parsed", m)
		}
	}
	for _, m := range []int{30, 10080} {
		if _, err := compileSet(t, tc{"", writableAll + cadence(m)}); err != nil {
			t.Errorf("cadenceMinutes %d: %v", m, err)
		}
	}
	for _, m := range []int{0, 29, 10081, -5} {
		d := testDefaults()
		d.TrainCadenceMinutes = m
		if _, err := Compile(buildSet(t, tc{"", writableAll}), testBaseline(), d); err == nil {
			t.Errorf("default TrainCadenceMinutes %d compiled", m)
		}
	}
}

func TestTrustDigest_CoversTrainCadence(t *testing.T) { // PIP-11
	t.Parallel()
	a, b := testDefaults(), testDefaults()
	b.TrainCadenceMinutes = 60
	if TrustDigest(testBaseline(), a) == TrustDigest(testBaseline(), b) {
		t.Error("the trust digest ignores the train cadence default")
	}
}

func TestUnionEffective_SupersetOfResolve(t *testing.T) { // PIP-5
	t.Parallel()
	p := mustCompile(t,
		tc{"", writableAll + unionGates(gateItem("smoke2", rev40, true))},
		tc{"svc/a", unionGates(gateItem("a-e2e", rev40, true))},
		tc{"svc/b", unionGates(gateItem("b-e2e", rev40, false))},
		tc{"svc/b/deep", unionGates(gateItem("deep", rev40, true))},
	)
	u, err := p.UnionEffective()
	if err != nil {
		t.Fatalf("UnionEffective: %v", err)
	}
	if u.Revision != p.Revision() || u.InstallRevision != p.base.InstallRevision {
		t.Errorf("revisions = %q, %q", u.Revision, u.InstallRevision)
	}
	if len(u.VerifyGates) != 0 || len(u.Oracles) != 0 || len(u.Conflicts) != 0 {
		t.Errorf("verify = %d, oracles = %d, conflicts = %v", len(u.VerifyGates), len(u.Oracles), u.Conflicts)
	}
	have := map[identity]Obligation{}
	for _, o := range u.UnionGates {
		have[identity{o.Gate.Key(), o.Gate.WorkflowRevision}] = o
	}
	for _, paths := range [][]string{{"x"}, {"svc/a/x"}, {"svc/b/x"}, {"svc/b/deep/x"}, {"svc/a/x", "svc/b/deep/x", "other"}} {
		eff, rerr := p.Resolve(paths)
		if rerr != nil {
			t.Fatal(rerr)
		}
		for _, o := range eff.UnionGates {
			got, ok := have[identity{o.Gate.Key(), o.Gate.WorkflowRevision}]
			if !ok {
				t.Errorf("%v: UnionEffective lacks %s", paths, o.Gate.CheckID)
			} else if o.Gate.Mandatory && !got.Gate.Mandatory {
				t.Errorf("%v: %s is mandatory in Resolve and advisory in UnionEffective", paths, o.Gate.CheckID)
			}
		}
	}
	if len(u.UnionGates) != 5 { // the baseline's smoke and the four declared
		t.Errorf("UnionGates = %d, want 5", len(u.UnionGates))
	}
}

func TestUnionEffective_SiblingVerifyPinsDoNotConflict(t *testing.T) {
	t.Parallel()
	p := mustCompile(t,
		tc{"", writableAll},
		tc{"svc-a", verifyGates(gateItem("build", rev40, true))},
		tc{"svc-b", verifyGates(gateItem("build", revB, true))},
	)
	u, err := p.UnionEffective()
	if err != nil {
		t.Fatalf("UnionEffective: %v", err)
	}
	if len(u.Conflicts) != 0 {
		t.Errorf("Conflicts = %v, want none: a train has no Verify stage", u.Conflicts)
	}
}

func TestUnionEffective_SiblingUnionPinsConflict(t *testing.T) { // PIP-5
	t.Parallel()
	p := mustCompile(t,
		tc{"", writableAll},
		tc{"svc-a", unionGates(gateItem("e2e", rev40, true))},
		tc{"svc-b", unionGates(gateItem("e2e", revB, true))},
	)
	u, err := p.UnionEffective()
	if err != nil {
		t.Fatalf("UnionEffective: %v", err)
	}
	if len(u.Conflicts) != 1 || u.Conflicts[0].Stage != "union" {
		t.Errorf("Conflicts = %v, want one union conflict", u.Conflicts)
	}
}

func TestUnionEffective_NoPathLimit(t *testing.T) {
	t.Parallel()
	// A tree with more files than Resolve accepts: UnionEffective walks no paths.
	p := mustCompile(t, tc{"", writableAll + unionGates(gateItem("e2e", rev40, true))})
	paths := manyPaths("", MaxResolvePaths+1)
	if _, err := p.Resolve(paths); !errors.Is(err, ErrTooComplex) {
		t.Fatalf("Resolve of %d paths: %v, want ErrTooComplex", len(paths), err)
	}
	if _, err := p.UnionEffective(); err != nil {
		t.Errorf("UnionEffective: %v", err)
	}
}
