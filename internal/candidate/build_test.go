// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/switches"
)

func TestBuild_PinsEveryInput(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	f.in.Proposal = map[string]string{"featA": "on"}
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
	m := f.mustBuild(t)

	if m.ID() == "" || !strings.HasPrefix(m.ID(), "sha256:") {
		t.Errorf("ID = %q", m.ID())
	}
	if m.Forge() != "github" || m.Repo() != "R_kgDO1" || m.Source() != sha(1) || m.ArtifactDigest() != digest1 {
		t.Errorf("accessors differ from input: %s %s %s %s", m.Forge(), m.Repo(), m.Source(), m.ArtifactDigest())
	}
	set, err := switches.Detect(t.Context(), f.trees.trees[sha(1)], switches.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	wantSet, err := set.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if m.FlagSet() != wantSet {
		t.Errorf("FlagSet = %s, want %s", m.FlagSet(), wantSet)
	}
	if len(m.ReleaseDefaults()) != len(set.Keys()) || len(m.Flags()) != len(set.Keys()) {
		t.Errorf("defaults %d, flags %d, keys %d", len(m.ReleaseDefaults()), len(m.Flags()), len(set.Keys()))
	}
	for i, k := range set.Keys() {
		if m.ReleaseDefaults()[i].Key != k || m.Flags()[i].Key != k {
			t.Errorf("index %d: want key %s", i, k)
		}
	}
	if got := flagByKey(m.Flags(), "featA"); got.Mode != ModeFixed || got.Variant != "on" || got.Value == "" {
		t.Errorf("featA = %+v, want fixed on", got)
	}
	if got := flagByKey(m.ReleaseDefaults(), "featA"); got.Mode != ModeDefined || got.Variant != "off" {
		t.Errorf("featA default = %+v", got)
	}
	for _, k := range []string{"featB", "rate", "tgt"} {
		if diff := cmp.Diff(flagByKey(m.ReleaseDefaults(), k), flagByKey(m.Flags(), k)); diff != "" {
			t.Errorf("%s: a proposal on featA changed it (-default +flags):\n%s", k, diff)
		}
	}
	wantPolicy := PolicyPin{Revision: sha(10), InstallRevision: sha(11), UnionGates: []Obligation{
		{Gate: gateRef("e2e", sha(13)), Mandatory: true},
		{Gate: gateRef("lint", sha(14))},
		{Gate: gateRef("unit", sha(12)), Mandatory: true},
	}}
	if diff := cmp.Diff(wantPolicy, m.Policy()); diff != "" {
		t.Errorf("policy (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(f.in.Dependencies, m.Dependencies()); diff != "" {
		t.Errorf("dependencies (-want +got):\n%s", diff)
	}
	wantProv := Provenance{ArtifactClaim: ArtifactClaim{Forge: "github", Repo: "R_kgDO1", Source: sha(1), Digest: digest1}, Builder: "ci-builder", Evidence: "attestation-1"}
	if diff := cmp.Diff(wantProv, m.Provenance()); diff != "" {
		t.Errorf("provenance (-want +got):\n%s", diff)
	}
	if f.ver.count() != 1 {
		t.Errorf("verifier called %d times", f.ver.count())
	}
}

func TestBuild_RejectsUnverifiedArtifact(t *testing.T) { // PIP-14, SEC-1
	t.Parallel()
	echo := func(mut func(*Provenance)) func(ArtifactClaim) (Provenance, error) {
		return func(c ArtifactClaim) (Provenance, error) {
			p := Provenance{ArtifactClaim: c, Builder: "b", Evidence: "e"}
			mut(&p)
			return p, nil
		}
	}
	tests := map[string]func(ArtifactClaim) (Provenance, error){
		"denied": func(ArtifactClaim) (Provenance, error) {
			return Provenance{}, fmt.Errorf("no attestation: %w", ErrUnverifiedArtifact)
		},
		"other source":    echo(func(p *Provenance) { p.Source = sha(2) }),
		"other digest":    echo(func(p *Provenance) { p.Digest = digest2 }),
		"other repo":      echo(func(p *Provenance) { p.Repo = "R_other" }),
		"other forge":     echo(func(p *Provenance) { p.Forge = "gitlab" }),
		"empty builder":   echo(func(p *Provenance) { p.Builder = "" }),
		"empty evidence":  echo(func(p *Provenance) { p.Evidence = "" }),
		"control builder": echo(func(p *Provenance) { p.Builder = "ci\nbuilder" }),
		"long evidence":   echo(func(p *Provenance) { p.Evidence = strings.Repeat("x", 257) }),
	}
	for name, fn := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.ver.fn = fn
			m, err := f.build(t)
			re := rejectOf(t, err)
			if !re.Has(CodeUnverifiedArtifact) {
				t.Errorf("reasons = %+v", re.Reasons)
			}
			if m.ID() != "" {
				t.Errorf("manifest returned with ID %s", m.ID())
			}
		})
	}
	t.Run("verifier failure is not a denial", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("registry unreachable")
		f := newFixture(t)
		f.ver.fn = func(ArtifactClaim) (Provenance, error) { return Provenance{}, boom }
		_, err := f.build(t)
		var re *RejectError
		if !errors.Is(err, boom) || errors.As(err, &re) {
			t.Errorf("err = %v, want wrapped boom and no RejectError", err)
		}
	})
}

func TestBuild_RejectsDetectProblems(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	f.trees.trees[sha(1)] = mkTree(t, map[string]string{flagsPath: `{` + schemaKey + `,"flags":{"a":` + offBool + `,"a":` + offBool + `}}`})
	_, err := f.build(t)
	if re := rejectOf(t, err); !re.Has(CodeFlagProblems) {
		t.Errorf("reasons = %+v", re.Reasons)
	}
}

func TestBuild_RejectsMissingFlagValue(t *testing.T) { // PIP-14
	t.Parallel()
	conflicting := map[string]string{
		"src/flagd/a.flagd.json": flagdDoc(map[string]string{"x": offBool}),
		"src/flagd/b.flagd.json": flagdDoc(map[string]string{"x": `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`}),
	}
	for _, proposal := range []map[string]string{nil, {"x": "on"}} {
		f := newFixture(t)
		f.trees.trees[sha(1)] = mkTree(t, conflicting)
		f.in.Proposal = proposal
		_, err := f.build(t)
		re := rejectOf(t, err)
		if !re.Has(CodeMissingFlagValue) || re.Reasons[0].Key != "x" {
			t.Errorf("proposal %v: reasons = %+v", proposal, re.Reasons)
		}
	}
}

func TestBuild_CodeDefaultFlags(t *testing.T) { // PIP-14
	t.Parallel()
	files := map[string]string{
		flagsPath: flagdDoc(map[string]string{
			"disabled":  `{"state":"DISABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}`,
			"nodefault": `{"state":"ENABLED","variants":{"on":true,"off":false}}`,
			"emptydef":  `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":""}`,
		}),
		"flags.json": `{"flags":{"manifestOnly":{"flagType":"boolean","defaultValue":false}}}`,
	}
	f := newFixture(t)
	f.trees.trees[sha(1)] = mkTree(t, files)
	m := f.mustBuild(t)
	for _, k := range []string{"disabled", "nodefault", "emptydef", "manifestOnly"} {
		want := FlagValue{Key: k, Mode: ModeCodeDefault}
		if diff := cmp.Diff(want, flagByKey(m.ReleaseDefaults(), k)); diff != "" {
			t.Errorf("%s release default (-want +got):\n%s", k, diff)
		}
	}
	f.in.Proposal = map[string]string{"disabled": "on"}
	m = f.mustBuild(t)
	if got := flagByKey(m.Flags(), "disabled"); got.Mode != ModeFixed || got.Variant != "on" {
		t.Errorf("disabled with proposal = %+v, want fixed on", got)
	}
	f.in.Proposal = map[string]string{"manifestOnly": "on"}
	_, err := f.build(t)
	if re := rejectOf(t, err); !re.Has(CodeNotConfigurable) {
		t.Errorf("reasons = %+v", re.Reasons)
	}
}

func TestBuild_TargetedFlagModes(t *testing.T) { // PIP-14
	t.Parallel()
	data, err := os.ReadFile("../switches/testdata/otel-fc7f2a68dcf9/src/flagd/demo.flagd.json")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.trees.trees[sha(1)] = mkTree(t, map[string]string{"src/flagd/demo.flagd.json": string(data)})
	base := f.mustBuild(t)
	if got := flagByKey(base.Flags(), "productCatalogFailure"); got.Mode != ModeDefined || got.Variant != "off" {
		t.Errorf("productCatalogFailure = %+v, want defined off", got)
	}
	f.in.Proposal = map[string]string{"productCatalogFailure": "off"}
	fixed := f.mustBuild(t)
	if got := flagByKey(fixed.Flags(), "productCatalogFailure"); got.Mode != ModeFixed {
		t.Errorf("productCatalogFailure = %+v, want fixed", got)
	}
	if fixed.ID() == base.ID() {
		t.Error("fixing a targeted flag at its default variant kept the ID")
	}

	g := newFixture(t)
	plain := g.mustBuild(t)
	g.in.Proposal = map[string]string{"featA": "off"}
	if same := g.mustBuild(t); same.ID() != plain.ID() {
		t.Error("proposing a non-targeted flag at its default variant changed the ID")
	}
}

func TestBuild_RejectsUnknownProposal(t *testing.T) { // PIP-14
	t.Parallel()
	big := make(map[string]string, MaxProposal+1)
	for i := range MaxProposal + 1 {
		big[fmt.Sprintf("k%d", i)] = "on"
	}
	tests := []struct {
		name     string
		proposal map[string]string
		code     Code
	}{
		{"unknown key", map[string]string{"nope": "on"}, CodeUnknownFlag},
		{"unknown variant", map[string]string{"featA": "maybe"}, CodeUnknownVariant},
		{"invalid UTF-8 key", map[string]string{"bad\xff": "on"}, CodeUnknownFlag},
		{"too many", big, CodeTooManyProposals},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.in.Proposal = tc.proposal
			_, err := f.build(t)
			re := rejectOf(t, err)
			if !re.Has(tc.code) {
				t.Errorf("reasons = %+v, want %s", re.Reasons, tc.code)
			}
			if tc.code == CodeTooManyProposals && len(re.Reasons) != 1 {
				t.Errorf("per-key proposal checks ran: %d reasons", len(re.Reasons))
			}
		})
	}
}

func TestBuild_Dependencies(t *testing.T) { // PIP-14
	t.Parallel()
	files := map[string]string{
		flagsPath: flagdDoc(map[string]string{
			"featA": offBool, "featB": offBool,
			"dis": `{"state":"DISABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}`,
			"tgt": tgtFlag,
			"req": `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on","targeting":{"if":[{"==":[{"var":"u"},"x"]},"off","on"]}}`,
		}),
		"flags.json": `{"flags":{"manifestOnly":{"flagType":"boolean","defaultValue":false}}}`,
	}
	dep := func(sw, when, req, is string) Dependency {
		return Dependency{Switch: sw, When: when, Requires: req, Is: is}
	}
	many := make([]Dependency, MaxDependencies+1)
	for i := range many {
		many[i] = dep("featA", "on", "featB", "on")
	}
	tests := []struct {
		name     string
		proposal map[string]string
		deps     []Dependency
		code     Code // empty for success
	}{
		{"satisfied", map[string]string{"featA": "on", "featB": "on"}, []Dependency{dep("featA", "on", "featB", "on")}, ""},
		{"unsatisfied", map[string]string{"featA": "on"}, []Dependency{dep("featA", "on", "featB", "on")}, CodeUnsatisfiedDep},
		{"vacuous", nil, []Dependency{dep("featA", "on", "featB", "on")}, ""},
		{"trigger code-default", nil, []Dependency{dep("dis", "off", "featB", "off")}, CodeUnsatisfiedDep},
		{"required code-default", map[string]string{"featA": "on"}, []Dependency{dep("featA", "on", "dis", "on")}, CodeUnsatisfiedDep},
		{"targeted trigger", nil, []Dependency{dep("tgt", "on", "featB", "on")}, CodeUnsatisfiedDep},
		{"targeted trigger off-default", nil, []Dependency{dep("tgt", "off", "featB", "on")}, CodeUnsatisfiedDep},
		{"targeted required", map[string]string{"featA": "on"}, []Dependency{dep("featA", "on", "req", "on")}, CodeUnsatisfiedDep},
		{"fixed targeted is known", map[string]string{"featA": "on", "tgt": "on"}, []Dependency{dep("featA", "on", "tgt", "on")}, ""},
		{"unknown key", nil, []Dependency{dep("nope", "on", "featB", "on")}, CodeInvalidDependency},
		{"unknown variant", nil, []Dependency{dep("featA", "maybe", "featB", "on")}, CodeInvalidDependency},
		{"manifest-only key", nil, []Dependency{dep("featA", "on", "manifestOnly", "on")}, CodeInvalidDependency},
		{"self", nil, []Dependency{dep("featA", "on", "featA", "on")}, CodeInvalidDependency},
		{"duplicate", nil, []Dependency{dep("featA", "on", "featB", "on"), dep("featA", "on", "featB", "on")}, CodeInvalidDependency},
		{"too many", nil, many, CodeTooManyDependencies},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.trees.trees[sha(1)] = mkTree(t, files)
			f.in.Proposal, f.in.Dependencies = tc.proposal, tc.deps
			m, err := f.build(t)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("Build: %v", err)
				}
				if len(m.Dependencies()) != len(tc.deps) {
					t.Errorf("dependencies = %v", m.Dependencies())
				}
				return
			}
			if re := rejectOf(t, err); !re.Has(tc.code) {
				t.Errorf("reasons = %+v, want %s", re.Reasons, tc.code)
			}
		})
	}
}

func TestBuild_PolicyConflictRejected(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	f.in.Policy.Conflicts = []contract.Conflict{{}}
	_, err := f.build(t)
	if re := rejectOf(t, err); !re.Has(CodePolicyConflict) {
		t.Errorf("reasons = %+v", re.Reasons)
	}
}

func TestBuild_InvalidInput(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*fixture) (TreeReader, ArtifactVerifier){
		"uppercase source": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Source = strings.ToUpper(sha(10))
			return f.trees, f.ver
		},
		"39-char source": func(f *fixture) (TreeReader, ArtifactVerifier) { f.in.Source = sha(1)[:39]; return f.trees, f.ver },
		"digest no prefix": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.ArtifactDigest = digest1[7:]
			return f.trees, f.ver
		},
		"sha512 digest": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.ArtifactDigest = "sha512:" + strings.Repeat("1", 128)
			return f.trees, f.ver
		},
		"nil policy": func(f *fixture) (TreeReader, ArtifactVerifier) { f.in.Policy = nil; return f.trees, f.ver },
		"empty install rev": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Policy.InstallRevision = ""
			return f.trees, f.ver
		},
		"short revision": func(f *fixture) (TreeReader, ArtifactVerifier) { f.in.Policy.Revision = "pol1"; return f.trees, f.ver },
		"empty repo":     func(f *fixture) (TreeReader, ArtifactVerifier) { f.in.Repo = ""; return f.trees, f.ver },
		"slash repo": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Repo = forge.RepoID("acme/shop")
			return f.trees, f.ver
		},
		"control repo": func(f *fixture) (TreeReader, ArtifactVerifier) { f.in.Repo = "R\n1"; return f.trees, f.ver },
		"zero-width repo": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Repo = "R\u200b1"
			return f.trees, f.ver
		},
		"bidi repo": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Repo = "R\u202e1"
			return f.trees, f.ver
		},
		"bad forge": func(f *fixture) (TreeReader, ArtifactVerifier) { f.in.Forge = "GitHub"; return f.trees, f.ver },
		"empty gate field": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Policy.UnionGates[0].Gate.CheckID = ""
			return f.trees, f.ver
		},
		"gate zero-width character": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Policy.UnionGates[0].Gate.ProducerID = "github-app:1\u200b"
			return f.trees, f.ver
		},
		"gate invalid utf-8": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Policy.UnionGates[0].Gate.CheckID = "unit\xff"
			return f.trees, f.ver
		},
		"gate revision not a commit": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Policy.UnionGates[0].Gate.WorkflowRevision = "main"
			return f.trees, f.ver
		},
		"long proposal key": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Proposal = map[string]string{strings.Repeat("a", 1<<20): "on"}
			return f.trees, f.ver
		},
		"long dependency field": func(f *fixture) (TreeReader, ArtifactVerifier) {
			f.in.Dependencies = []Dependency{{Switch: strings.Repeat("a", 2000), When: "on", Requires: "featB", Is: "on"}}
			return f.trees, f.ver
		},
		"nil trees":    func(f *fixture) (TreeReader, ArtifactVerifier) { return nil, f.ver },
		"nil verifier": func(f *fixture) (TreeReader, ArtifactVerifier) { return f.trees, nil },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			trees, ver := mut(f)
			_, err := Build(t.Context(), trees, ver, f.in)
			if !errors.Is(err, ErrInvalidInput) {
				t.Errorf("err = %v, want ErrInvalidInput", err)
			}
			if f.ver.count() != 0 {
				t.Error("verifier was called")
			}
		})
	}
}

func TestBuild_TreeAndDetectErrorsPropagate(t *testing.T) {
	t.Parallel()
	boom := errors.New("tree unavailable")
	f := newFixture(t)
	f.trees.err = boom
	if _, err := f.build(t); !errors.Is(err, boom) {
		t.Errorf("tree error: err = %v", err)
	}

	g := newFixture(t)
	g.trees.trees[sha(1)] = bigTree(t)
	_, err := g.build(t)
	if !errors.Is(err, switches.ErrTooLarge) {
		t.Errorf("detect error: err = %v, want ErrTooLarge", err)
	}
	var re *RejectError
	if errors.As(err, &re) {
		t.Error("a Detect error must not be a RejectError")
	}
}

// bigTree has more definitions of one key than DefaultLimits allows.
func bigTree(t *testing.T) fs.FS {
	t.Helper()
	files := map[string]string{}
	for i := range switches.DefaultLimits().MaxDefinitionsPerKey + 1 {
		files[fmt.Sprintf("src/flagd/f%d.flagd.json", i)] = flagdDoc(map[string]string{"x": offBool})
	}
	return mkTree(t, files)
}

func TestBuild_RejectErrorQuotesAndCaps(t *testing.T) { // SEC-1
	t.Parallel()
	f := newFixture(t)
	evil := "x\n**bold** [l](http://e.example) \x1b[31m"
	f.in.Proposal = map[string]string{evil: "on"}
	_, err := f.build(t)
	msg := err.Error()
	if strings.ContainsAny(msg, "\n\x1b") || strings.Contains(msg, evil) {
		t.Errorf("Error() embeds raw text: %q", msg)
	}
	if !strings.Contains(msg, `\n`) {
		t.Errorf("Error() does not show the quoted key: %q", msg)
	}

	g := newFixture(t)
	g.in.Proposal = map[string]string{}
	for i := range MaxReasons + 40 {
		g.in.Proposal[fmt.Sprintf("unknown%04d", i)] = "on"
	}
	_, err = g.build(t)
	re := rejectOf(t, err)
	if len(re.Reasons) != MaxReasons || re.Omitted != 40 {
		t.Errorf("reasons %d, omitted %d", len(re.Reasons), re.Omitted)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("and %d more", MaxReasons+40-10)) {
		t.Errorf("Error() = %q", err.Error())
	}
}

func TestBuild_RejectErrorTextIsBounded(t *testing.T) { // SEC-1
	t.Parallel()
	e := &RejectError{Reasons: []Reason{{Code: CodeUnknownFlag, Key: strings.Repeat("k", 10<<10), Detail: strings.Repeat("d\u00e9", 5<<10)}}}
	msg := e.Error()
	if len(msg) >= 2<<10 || !strings.Contains(msg, "...") {
		t.Errorf("Error() has %d bytes, marker present = %v", len(msg), strings.Contains(msg, "..."))
	}
}

func TestBuild_TargetedFlagWithoutDefaultIsDefined(t *testing.T) { // PIP-14
	t.Parallel()
	files := map[string]string{flagsPath: flagdDoc(map[string]string{
		"noDef": `{"state":"ENABLED","variants":{"on":true,"off":false},"targeting":{"if":[{"==":[{"var":"u"},"x"]},"on","off"]}}`,
		"featB": offBool,
	})}
	f := newFixture(t)
	f.trees.trees[sha(1)] = mkTree(t, files)
	m := f.mustBuild(t)
	if v := flagByKey(m.Flags(), "noDef"); v.Mode != ModeDefined || v.Variant != "" || v.Value != "" {
		t.Errorf("noDef = %+v, want defined with no variant", v)
	}
	g := newFixture(t)
	g.trees.trees[sha(1)] = mkTree(t, files)
	g.in.Dependencies = []Dependency{{Switch: "noDef", When: "on", Requires: "featB", Is: "off"}}
	_, err := g.build(t)
	if re := rejectOf(t, err); !re.Has(CodeUnsatisfiedDep) {
		t.Errorf("reasons = %+v, want %s", re.Reasons, CodeUnsatisfiedDep)
	}
}

func TestManifest_AccessorsReturnCopies(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
	m := f.mustBuild(t)
	id, canonical := m.ID(), string(m.Canonical())

	m.Flags()[0].Variant = "tampered"
	m.ReleaseDefaults()[0].Variant = "tampered"
	m.Dependencies()[0].Switch = "tampered"
	m.Policy().UnionGates[0].Mandatory = !m.Policy().UnionGates[0].Mandatory
	m.Canonical()[0] = 'X'
	f.in.Dependencies[0].Switch = "tampered"
	f.in.Policy.UnionGates[0].Gate.CheckID = "tampered"

	if m.Flags()[0].Variant == "tampered" || m.ReleaseDefaults()[0].Variant == "tampered" || m.Dependencies()[0].Switch == "tampered" {
		t.Error("an accessor exposes internal state")
	}
	if got := m.Policy().UnionGates[0].Gate.CheckID; got == "tampered" {
		t.Error("manifest aliases the input policy")
	}
	if m.ID() != id || string(m.Canonical()) != canonical {
		t.Error("identity changed")
	}
}

func TestBuild_EmptyVariantIsNotServable(t *testing.T) { // PIP-14
	t.Parallel()
	emptyVariant := `{"state":"ENABLED","variants":{"":true,"off":false},"defaultVariant":"off"}`
	files := map[string]string{flagsPath: flagdDoc(map[string]string{"featB": offBool, "e": emptyVariant})}
	dep := func(sw, when, req, is string) []Dependency {
		return []Dependency{{Switch: sw, When: when, Requires: req, Is: is}}
	}
	tests := []struct {
		name     string
		proposal map[string]string
		deps     []Dependency
		code     Code
	}{
		{"proposal", map[string]string{"e": ""}, nil, CodeUnknownVariant},
		{"dependency is", nil, dep("featB", "off", "e", ""), CodeInvalidDependency},
		{"dependency when", nil, dep("e", "", "featB", "off"), CodeInvalidDependency},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.trees.trees[sha(1)] = mkTree(t, files)
			f.in.Proposal, f.in.Dependencies = tc.proposal, tc.deps
			_, err := f.build(t)
			if re := rejectOf(t, err); !re.Has(tc.code) {
				t.Errorf("reasons = %+v, want %s", re.Reasons, tc.code)
			}
		})
	}
}

func TestBuild_InputScopedReasonsSurviveTruncation(t *testing.T) { // PIP-14, SEC-1
	t.Parallel()
	flags := func(variant string) string {
		fl := map[string]string{}
		for i := range MaxReasons + 44 {
			fl[fmt.Sprintf("k%04d", i)] = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"` + variant + `"}`
		}
		return flagdDoc(fl)
	}
	f := newFixture(t)
	f.trees.trees[sha(1)] = mkTree(t, map[string]string{"a.flagd.json": flags("on"), "b.flagd.json": flags("off")})
	f.ver.fn = func(ArtifactClaim) (Provenance, error) { return Provenance{}, ErrUnverifiedArtifact }
	_, err := f.build(t)
	re := rejectOf(t, err)
	if !re.Has(CodeUnverifiedArtifact) || re.Omitted == 0 || len(re.Reasons) != MaxReasons {
		t.Errorf("has unverified = %v, omitted = %d, kept = %d", re.Has(CodeUnverifiedArtifact), re.Omitted, len(re.Reasons))
	}
	if !strings.Contains(err.Error(), "unverified-artifact") {
		t.Errorf("Error() = %q", err.Error())
	}
}

func TestBuild_DependencyReasonsAreDistinct(t *testing.T) { // PIP-14
	t.Parallel()
	f := newFixture(t)
	deps := []Dependency{
		{Switch: "featA", When: "on", Requires: "featB", Is: "on"},
		{Switch: "featA", When: "on", Requires: "rate", Is: "high"},
	}
	f.in.Proposal, f.in.Dependencies = map[string]string{"featA": "on"}, deps
	_, err := f.build(t)
	re := rejectOf(t, err)
	var got []Dependency
	for _, r := range re.Reasons {
		if r.Code == CodeUnsatisfiedDep {
			got = append(got, r.Dependency)
		}
	}
	if diff := cmp.Diff(deps, got); diff != "" {
		t.Errorf("reason dependencies (-want +got):\n%s", diff)
	}
	if msg := err.Error(); !strings.Contains(msg, `requires="rate"`) || !strings.Contains(msg, `requires="featB"`) {
		t.Errorf("Error() does not name the dependencies: %q", msg)
	}
}

func TestBuild_HiddenCharactersRejected(t *testing.T) { // SEC-1
	t.Parallel()
	f := newFixture(t)
	f.ver.fn = func(c ArtifactClaim) (Provenance, error) {
		return Provenance{ArtifactClaim: c, Builder: "ci\u200b", Evidence: "e"}, nil
	}
	_, err := f.build(t)
	if re := rejectOf(t, err); !re.Has(CodeUnverifiedArtifact) {
		t.Errorf("reasons = %+v", re.Reasons)
	}
}
