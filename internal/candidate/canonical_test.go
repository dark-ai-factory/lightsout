// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"bytes"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

var update = flag.Bool("update", false, "update golden files")

func TestID_ChangesWithEveryPinnedInput(t *testing.T) { // PIP-14
	t.Parallel()
	base := newFixture(t)
	base.in.Proposal = map[string]string{"featA": "on"}
	base.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
	baseM := base.mustBuild(t)

	// Trees are built here, on the parent test, and only read by the parallel subtests.
	withTree := func(f *fixture, sha2 string, tree fs.FS) {
		f.trees.trees[sha2] = tree
		f.in.Source = sha2
	}
	link := func(c string) gittree.Entry {
		return gittree.Entry{Path: "vendor/sub", Mode: gittree.ModeGitlink, SHA: c}
	}
	edited := baseFiles()
	edited[flagsPath] = flagdDoc(map[string]string{"featA": offBool, "featB": strings.Replace(offBool, `"off":false`, `"off":false,"x":true`, 1), "rate": rateFlag, "tgt": tgtFlag})
	described := baseFiles()
	described[flagsPath] = strings.Replace(described[flagsPath], `"featA":{`, `"featA":{"description":"new words",`, 1)

	rateHigh := baseFiles()
	rateHigh[flagsPath] = flagdDoc(map[string]string{"featA": offBool, "featB": offBool, "rate": strings.Replace(rateFlag, `"defaultVariant":"low"`, `"defaultVariant":"high"`, 1), "tgt": tgtFlag})

	plainTree, rateHighTree, editedTree, describedTree, linkTree := mkTree(t, baseFiles()), mkTree(t, rateHigh), mkTree(t, edited), mkTree(t, described), mkTree(t, baseFiles(), link(sha(7)))
	tests := []struct {
		name string
		mut  func(*fixture)
		want []Field
	}{
		{"forge", func(f *fixture) { f.in.Forge = "ghes" }, []Field{FieldForge}},
		{"repo", func(f *fixture) { f.in.Repo = "R_other" }, []Field{FieldRepo}},
		{"source with identical tree", func(f *fixture) { withTree(f, sha(2), plainTree) }, []Field{FieldSource}},
		{"artifact digest", func(f *fixture) { f.in.ArtifactDigest = digest2 }, []Field{FieldArtifact}},
		{"revision", func(f *fixture) { f.in.Policy.Revision = sha(9) }, []Field{FieldPolicy}},
		{"install revision", func(f *fixture) { f.in.Policy.InstallRevision = sha(9) }, []Field{FieldPolicy}},
		{"union gate added", func(f *fixture) { f.in.Policy.UnionGates = append(f.in.Policy.UnionGates, union("sec", sha(5), true)) }, []Field{FieldPolicy}},
		{"union gate removed", func(f *fixture) { f.in.Policy.UnionGates = f.in.Policy.UnionGates[:2] }, []Field{FieldPolicy}},
		{"union gate revision", func(f *fixture) { f.in.Policy.UnionGates[0].Gate.WorkflowRevision = sha(9) }, []Field{FieldPolicy}},
		{"union gate mandatory", func(f *fixture) { f.in.Policy.UnionGates[2].Gate.Mandatory = true }, []Field{FieldPolicy}},
		{"flag file runtime change", func(f *fixture) { withTree(f, sha(2), editedTree) }, []Field{FieldSource, FieldFlagSet}},
		{"release default change", func(f *fixture) { withTree(f, sha(2), rateHighTree) }, []Field{FieldSource, FieldFlagSet, FieldReleaseDefaults, FieldFlags}},
		{"proposal", func(f *fixture) { f.in.Proposal = map[string]string{"featA": "on", "rate": "high"} }, []Field{FieldFlags}},
		{"dependencies", func(f *fixture) { f.in.Dependencies = nil }, []Field{FieldDependencies}},
		{"description-only change", func(f *fixture) { withTree(f, sha(2), describedTree) }, []Field{FieldSource}},
		{"gitlink added", func(f *fixture) { withTree(f, sha(2), linkTree) }, []Field{FieldSource, FieldFlagSet}},
	}
	// A gitlink changes FlagSet because opaque entries are part of the set digest. A bump of the commit it points
	// at is invisible to the scan, so it changes only Source (the last subtest).
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.in.Proposal = map[string]string{"featA": "on"}
			f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
			f.in.Policy = baseEff()
			f.in.Policy.UnionGates[2].Gate.Mandatory = false
			tc.mut(f)
			m := f.mustBuild(t)
			if m.ID() == baseM.ID() {
				t.Fatal("ID unchanged")
			}
			if diff := cmp.Diff(tc.want, Diff(baseM, m)); diff != "" {
				t.Errorf("Diff (-want +got):\n%s", diff)
			}
		})
	}
	if Diff(baseM, baseM) != nil {
		t.Error("Diff of equal manifests is not nil")
	}

	t.Run("gitlink commit bump changes only source", func(t *testing.T) {
		t.Parallel()
		a, b := newFixture(t), newFixture(t)
		withTree(a, sha(2), linkTree)
		withTree(b, sha(3), mkTree(t, baseFiles(), link(sha(8))))
		ma, mb := a.mustBuild(t), b.mustBuild(t)
		if ma.ID() == mb.ID() {
			t.Fatal("ID unchanged")
		}
		if diff := cmp.Diff([]Field{FieldSource}, Diff(ma, mb)); diff != "" {
			t.Errorf("Diff (-want +got):\n%s", diff)
		}
	})
}

func TestID_StableAcrossProvenanceAndOrder(t *testing.T) { // PIP-14
	t.Parallel()
	mk := func(mut func(*fixture)) Manifest {
		f := newFixture(t)
		f.in.Proposal = map[string]string{"featA": "on", "featB": "on", "rate": "high"}
		f.in.Dependencies = []Dependency{
			{Switch: "featA", When: "on", Requires: "featB", Is: "on"},
			{Switch: "featB", When: "on", Requires: "rate", Is: "high"},
		}
		mut(f)
		return f.mustBuild(t)
	}
	base := mk(func(*fixture) {})
	tests := map[string]func(*fixture){
		"other builder and evidence": func(f *fixture) {
			f.ver.fn = func(c ArtifactClaim) (Provenance, error) {
				return Provenance{ArtifactClaim: c, Builder: "other-builder", Evidence: "other-evidence"}, nil
			}
		},
		"dependency order": func(f *fixture) { slices.Reverse(f.in.Dependencies) },
		"union gate order": func(f *fixture) { slices.Reverse(f.in.Policy.UnionGates) },
		"duplicate gate":   func(f *fixture) { f.in.Policy.UnionGates = append(f.in.Policy.UnionGates, f.in.Policy.UnionGates[0]) },
	}
	for name, mut := range tests {
		if got := mk(mut); got.ID() != base.ID() {
			t.Errorf("%s: ID changed", name)
		}
	}
	// A map has no order to vary, so build the proposal twice to cover iteration order.
	for range 20 {
		if got := mk(func(*fixture) {}); got.ID() != base.ID() {
			t.Fatal("ID not deterministic")
		}
	}
	a, b := newFixture(t), newFixture(t)
	a.in.Dependencies = nil
	b.in.Dependencies = []Dependency{}
	if a.mustBuild(t).ID() != b.mustBuild(t).ID() {
		t.Error("nil and empty dependencies differ")
	}
}

func TestCanonical_NoHTMLEscaping(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	f.trees.trees[sha(1)] = mkTree(t, map[string]string{flagsPath: flagdDoc(map[string]string{
		"x": `{"state":"ENABLED","variants":{"a<b>&c":true,"d":false},"defaultVariant":"d"}`,
	})})
	f.in.Proposal = map[string]string{"x": "a<b>&c"}
	m := f.mustBuild(t)
	if !bytes.Contains(m.Canonical(), []byte(`"variant":"a<b>&c"`)) {
		t.Errorf("canonical form escapes HTML: %s", m.Canonical())
	}
}

// flagJSON mirrors the canonical form of a flag, with its own field names, so the test does not reuse the encoder's types.
type flagJSON struct {
	Key     string `json:"key"`
	Mode    string `json:"mode"`
	Variant string `json:"variant"`
	Value   string `json:"value"`
}

type depJSON struct {
	Switch   string `json:"switch"`
	When     string `json:"when"`
	Requires string `json:"requires"`
	Is       string `json:"is"`
}

type mirror struct {
	Format   string `json:"format"`
	Forge    string `json:"forge"`
	Repo     string `json:"repo"`
	Source   string `json:"source"`
	Artifact string `json:"artifact"`
	Policy   struct {
		Revision        string `json:"revision"`
		InstallRevision string `json:"installRevision"`
		UnionGates      []struct {
			ProducerID       string `json:"producerId"`
			WorkflowID       string `json:"workflowId"`
			WorkflowRevision string `json:"workflowRevision"`
			CheckID          string `json:"checkId"`
			Mandatory        bool   `json:"mandatory"`
		} `json:"unionGates"`
	} `json:"policy"`
	FlagSet         string     `json:"flagSet"`
	ReleaseDefaults []flagJSON `json:"releaseDefaults"`
	Flags           []flagJSON `json:"flags"`
	Dependencies    []depJSON  `json:"dependencies"`
}

func TestCanonical_RoundTripLossless(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	f.in.Proposal = map[string]string{"featA": "on", "rate": "high"}
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
	m := f.mustBuild(t)

	var got mirror
	if err := json.Unmarshal(m.Canonical(), &got); err != nil {
		t.Fatalf("canonical is not JSON: %v", err)
	}
	if got.Format != "lightsout.candidate/v1" || got.Forge != m.Forge() || got.Repo != string(m.Repo()) ||
		got.Source != m.Source() || got.Artifact != m.ArtifactDigest() || got.FlagSet != m.FlagSet() {
		t.Errorf("scalar fields differ: %+v", got)
	}
	if got.Policy.Revision != m.Policy().Revision || got.Policy.InstallRevision != m.Policy().InstallRevision {
		t.Error("policy revisions differ")
	}
	var gates []Obligation
	for _, g := range got.Policy.UnionGates {
		gates = append(gates, Obligation{
			Gate:      contract.GateRef{ProducerID: g.ProducerID, WorkflowID: contract.WorkflowID(g.WorkflowID), WorkflowRevision: g.WorkflowRevision, CheckID: g.CheckID},
			Mandatory: g.Mandatory,
		})
	}
	if diff := cmp.Diff(m.Policy().UnionGates, gates); diff != "" {
		t.Errorf("union gates (-want +got):\n%s", diff)
	}
	toValues := func(in []flagJSON) []FlagValue {
		var out []FlagValue
		for _, v := range in {
			out = append(out, FlagValue{Key: v.Key, Mode: Mode(v.Mode), Variant: v.Variant, Value: v.Value})
		}
		return out
	}
	if diff := cmp.Diff(m.ReleaseDefaults(), toValues(got.ReleaseDefaults)); diff != "" {
		t.Errorf("release defaults (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(m.Flags(), toValues(got.Flags)); diff != "" {
		t.Errorf("flags (-want +got):\n%s", diff)
	}
	var deps []Dependency
	for _, d := range got.Dependencies {
		deps = append(deps, Dependency(d))
	}
	if diff := cmp.Diff(m.Dependencies(), deps); diff != "" {
		t.Errorf("dependencies (-want +got):\n%s", diff)
	}
	if strings.Contains(string(m.Canonical()), "ci-builder") || strings.Contains(string(m.Canonical()), "attestation-1") {
		t.Error("canonical form carries provenance")
	}
}

func TestCanonical_Golden(t *testing.T) { // PIP-14
	t.Parallel()
	data, err := os.ReadFile("../switches/testdata/otel-fc7f2a68dcf9/src/flagd/demo.flagd.json")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.trees.trees[sha(1)] = mkTree(t, map[string]string{"src/flagd/demo.flagd.json": string(data)})
	f.in.Proposal = map[string]string{"adFailure": "on", "productCatalogFailure": "off"}
	f.in.Dependencies = []Dependency{{Switch: "adFailure", When: "on", Requires: "adHighCpu", Is: "off"}}
	m := f.mustBuild(t)
	got := string(m.Canonical()) + "\n" + m.ID() + "\n"

	const golden = "testdata/otel.manifest.golden"
	if *update {
		if err = os.WriteFile(golden, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(string(want), got); diff != "" {
		t.Errorf("manifest differs from %s (-want +got):\n%s", golden, diff)
	}
}
