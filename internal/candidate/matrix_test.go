// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"errors"
	"io/fs"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/switches"
)

// matrixFixture is a fixture whose source tree has the given flags.
func matrixFixture(t *testing.T, flags map[string]string) *fixture {
	t.Helper()
	f := newFixture(t)
	f.trees = &fakeTrees{trees: map[string]fs.FS{sha(1): mkTree(t, map[string]string{flagsPath: flagdDoc(flags)})}}
	return f
}

func (f *fixture) matrix(t *testing.T, accepted []string, exact *Proposal) (Matrix, error) {
	t.Helper()
	return BuildMatrix(t.Context(), f.trees, f.ver, MatrixInput{Input: f.in, Accepted: accepted, Exact: exact})
}

func (f *fixture) mustMatrix(t *testing.T, accepted []string, exact *Proposal) Matrix {
	t.Helper()
	mx, err := f.matrix(t, accepted, exact)
	if err != nil {
		t.Fatalf("BuildMatrix: %v", err)
	}
	return mx
}

func ids(mx Matrix) map[Leg]string {
	out := map[Leg]string{}
	for _, l := range Legs() {
		if m, ok := mx.Leg(l); ok {
			out[l] = m.ID()
		}
	}
	return out
}

func TestBuildMatrix_FourLegsIdenticalConfigsShareID(t *testing.T) { // PIP-5
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	mx := f.mustMatrix(t, []string{"featA", "featB"}, nil)
	got := ids(mx)
	if len(got) != 4 {
		t.Fatalf("legs = %v", got)
	}
	// All-off sets nothing that differs from the defaults, and the default exact proposal is all-on.
	if got[LegAllOff] != got[LegReleaseDefaults] || got[LegExact] != got[LegAllOn] || got[LegAllOn] == got[LegAllOff] {
		t.Errorf("ids = %v", got)
	}
	if n := len(mx.Manifests()); n != 2 {
		t.Errorf("distinct manifests = %d, want 2", n)
	}
	if diff := cmp.Diff([]Leg{LegAllOn, LegExact}, mx.LegsOf(got[LegAllOn])); diff != "" {
		t.Errorf("LegsOf (-want +got):\n%s", diff)
	}
	if f.ver.count() != 1 {
		t.Errorf("the verifier was asked %d times, want once for the matrix", f.ver.count())
	}
	for _, m := range mx.Manifests() {
		if !slices.IsSortedFunc(mx.Manifests(), func(a, b Manifest) int { return compareStr(a.ID(), b.ID()) }) || m.Provenance().Builder == "" {
			t.Errorf("manifests are not sorted or lack provenance")
		}
	}
	// Each manifest equals what Build gives for the same proposal.
	built, err := Build(t.Context(), f.trees, f.ver, Input{
		Forge: f.in.Forge, Repo: f.in.Repo, Source: f.in.Source, ArtifactDigest: f.in.ArtifactDigest, Policy: f.in.Policy,
		Proposal: map[string]string{"featA": "on", "featB": "on"},
	})
	if err != nil || built.ID() != got[LegAllOn] {
		t.Errorf("Build of all-on = %s, %v; want %s", built.ID(), err, got[LegAllOn])
	}
	// The same artifact with no accepted switches is four identical legs.
	empty := f.mustMatrix(t, []string{}, nil)
	if n := len(empty.Manifests()); n != 1 {
		t.Errorf("no accepted switches: %d manifests, want 1", n)
	}
}

func compareStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func TestBuildMatrix_KeepsExistingFlagValues(t *testing.T) { // PIP-5
	t.Parallel()
	flags := baseFlags()
	flags["already"] = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`
	f := matrixFixture(t, flags)
	mx := f.mustMatrix(t, []string{"featA", "already"}, nil)
	rd, _ := mx.Leg(LegReleaseDefaults)
	allOn, _ := mx.Leg(LegAllOn)
	allOff, _ := mx.Leg(LegAllOff)
	// Switches that are not accepted keep their release default in every leg.
	for _, l := range []Manifest{allOn, allOff} {
		for _, key := range []string{"featB", "rate", "tgt"} {
			if diff := cmp.Diff(flagByKey(rd.Flags(), key), flagByKey(l.Flags(), key)); diff != "" {
				t.Errorf("%s changed (-release +leg):\n%s", key, diff)
			}
		}
	}
	// An accepted switch that is already on keeps its defined value, so on is not a new configuration for it.
	if diff := cmp.Diff(flagByKey(rd.Flags(), "already"), flagByKey(allOn.Flags(), "already")); diff != "" {
		t.Errorf("already-on switch changed (-release +all-on):\n%s", diff)
	}
	if v := flagByKey(allOn.Flags(), "featA"); v.Mode != ModeFixed || v.Variant != "on" {
		t.Errorf("featA in all-on = %+v", v)
	}
	if v := flagByKey(allOff.Flags(), "already"); v.Mode != ModeFixed || v.Variant != "off" {
		t.Errorf("already in all-off = %+v", v)
	}
	if diff := cmp.Diff(rd.ReleaseDefaults(), allOn.ReleaseDefaults()); diff != "" {
		t.Errorf("release defaults differ between legs:\n%s", diff)
	}
}

func TestBuildMatrix_NotSwitchable(t *testing.T) {
	t.Parallel()
	flags := baseFlags()
	flags["names"] = `{"state":"ENABLED","variants":{"enabled":true,"disabled":false},"defaultVariant":"disabled"}`
	flags["inverted"] = `{"state":"ENABLED","variants":{"on":false,"off":true},"defaultVariant":"on"}`
	flags["twoTrue"] = `{"state":"ENABLED","variants":{"a":true,"b":true,"c":false},"defaultVariant":"c"}`
	flags["oneVariant"] = `{"state":"ENABLED","variants":{"on":true},"defaultVariant":"on"}`
	f := matrixFixture(t, flags)

	// Variant values decide, not variant names.
	mx := f.mustMatrix(t, []string{"names", "inverted"}, nil)
	on, _ := mx.Leg(LegAllOn)
	if v := flagByKey(on.Flags(), "names"); v.Variant != "enabled" {
		t.Errorf("names all-on = %+v, want enabled", v)
	}
	if v := flagByKey(on.Flags(), "inverted"); v.Variant != "off" {
		t.Errorf("inverted all-on = %+v, want the variant whose value is true", v)
	}
	off, _ := mx.Leg(LegAllOff)
	if v := flagByKey(off.Flags(), "inverted"); v.Variant != "on" {
		t.Errorf("inverted all-off = %+v", v)
	}

	for _, key := range []string{"rate", "twoTrue", "oneVariant", "missing"} {
		_, err := f.matrix(t, []string{"featA", key}, nil)
		var me *MatrixRejectError
		if !errors.As(err, &me) {
			t.Fatalf("%s: err = %v, want *MatrixRejectError", key, err)
		}
		want := CodeNotSwitchable
		if key == "missing" {
			want = CodeUnknownFlag
		}
		for _, l := range []Leg{LegAllOn, LegAllOff, LegExact} {
			if re := me.Legs[l]; re == nil || !re.Has(want) {
				t.Errorf("%s: leg %s rejection = %v", key, l, re)
			}
		}
		if me.Legs[LegReleaseDefaults] != nil {
			t.Errorf("%s: release-defaults rejected", key)
		}
		if !me.Has(want) || me.Error() == "" {
			t.Errorf("%s: Has/Error", key)
		}
	}
	// An explicit exact proposal does not need the accepted switches to be switchable.
	if _, err := f.matrix(t, []string{"rate"}, &Proposal{Values: map[string]string{"featA": "on"}}); err == nil {
		t.Error("the all-on and all-off legs were built for a non-switchable key")
	}
}

// prereqFlags has prerequisites whose untargeted release default is on, so the closure may set them on without any
// feature owning them (a dependency never exempts an unaccepted switch).
func prereqFlags() map[string]string {
	flags := baseFlags()
	flags["prereq"] = onDefaultBool
	flags["other"] = onDefaultBool
	return flags
}

// prereqFlagsOff is baseFlags with a prerequisite that is off by default.
func prereqFlagsOff() map[string]string {
	flags := baseFlags()
	flags["prereq"] = offBool
	return flags
}

func TestBuildMatrix_PrerequisiteClosure(t *testing.T) { // PIP-5
	t.Parallel()
	f := matrixFixture(t, prereqFlags())
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "prereq", Is: "on"}}
	mx := f.mustMatrix(t, []string{"featA"}, nil)
	on, ok := mx.Leg(LegAllOn)
	if !ok {
		t.Fatalf("all-on unsatisfiable: %v", mx.Unsatisfiable(LegAllOn))
	}
	if v := flagByKey(on.Flags(), "prereq"); v.Variant != "on" {
		t.Errorf("prereq in all-on = %+v, want on", v)
	}
	off, _ := mx.Leg(LegAllOff)
	if v := flagByKey(off.Flags(), "prereq"); v.Mode != ModeDefined || v.Variant != "on" {
		t.Errorf("prereq in all-off = %+v, want its release default", v)
	}
	if diff := cmp.Diff(on.Dependencies(), off.Dependencies()); diff != "" {
		t.Errorf("dependencies differ across legs:\n%s", diff)
	}
	// Chains close to a fixpoint: prereq on requires other on.
	f.in.Dependencies = append(f.in.Dependencies, Dependency{Switch: "prereq", When: "on", Requires: "other", Is: "on"})
	chain := f.mustMatrix(t, []string{"featA"}, nil)
	on2, _ := chain.Leg(LegAllOn)
	if v := flagByKey(on2.Flags(), "other"); v.Variant != "on" {
		t.Errorf("other in all-on = %+v, want on through the chain", v)
	}
	// The release defaults leg is not closed: a trigger that is off needs nothing.
	rd, _ := chain.Leg(LegReleaseDefaults)
	if v := flagByKey(rd.Flags(), "prereq"); v.Mode != ModeDefined {
		t.Errorf("prereq at release defaults = %+v", v)
	}
}

func TestBuildMatrix_ClosureIndependentOfOrder(t *testing.T) { // PIP-5
	t.Parallel()
	onDefault := `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`
	deps := []Dependency{
		{Switch: "aaa", When: "off", Requires: "bbb", Is: "on"},
		{Switch: "zzz", When: "on", Requires: "aaa", Is: "on"},
		{Switch: "zzz", When: "on", Requires: "bbb", Is: "off"},
	}
	// Every order of the dependencies closes the same way: zzz on sets aaa on, so the release default of aaa never
	// triggers its requirement, and bbb is off. aaa is accepted: a dependency never turns on an unaccepted switch.
	for i, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		f := matrixFixture(t, map[string]string{"aaa": offBool, "bbb": onDefault, "zzz": offBool})
		for _, k := range order {
			f.in.Dependencies = append(f.in.Dependencies, deps[k])
		}
		mx, err := f.matrix(t, []string{"zzz", "aaa"}, nil)
		if err != nil {
			t.Fatalf("order %d: BuildMatrix: %v", i, err)
		}
		on, ok := mx.Leg(LegAllOn)
		if !ok {
			t.Fatalf("order %d: all-on is unsatisfiable: %v", i, mx.Unsatisfiable(LegAllOn))
		}
		for key, want := range map[string]string{"zzz": "on", "aaa": "on", "bbb": "off"} {
			if v := flagByKey(on.Flags(), key); v.Mode != ModeFixed || v.Variant != want {
				t.Errorf("order %d: %s in all-on = %+v, want fixed %s", i, key, v, want)
			}
		}
	}
}

// extremeRejection asserts that err rejects the leg as an unsatisfiable extreme with the closure code as detail, and
// returns the rejection.
func extremeRejection(t *testing.T, err error, leg Leg, detail string) *MatrixRejectError {
	t.Helper()
	var mre *MatrixRejectError
	if !errors.As(err, &mre) {
		t.Fatalf("err = %v, want a *MatrixRejectError", err)
	}
	re := mre.Legs[leg]
	if re == nil || !re.Has(CodeUnsatisfiableExtreme) {
		t.Fatalf("%s: err = %v, want %s", leg, err, CodeUnsatisfiableExtreme)
	}
	if diff := cmp.Diff([]Reason{{Code: CodeUnsatisfiableExtreme, Detail: detail}}, re.Reasons); diff != "" {
		t.Errorf("%s reasons (-want +got):\n%s", leg, diff)
	}
	return mre
}

func TestBuildMatrix_MutualExclusionUnsatisfiableExtreme(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}}
	// The extreme that cannot be built is a rejection, not a leg without a manifest; all-off and exact are fine.
	_, err := f.matrix(t, []string{"featA", "featB"}, &Proposal{Values: map[string]string{"featA": "on"}})
	mre := extremeRejection(t, err, LegAllOn, UnsatConflictsAccepted)
	if len(mre.Legs) != 1 {
		t.Errorf("rejected legs = %v, want only all-on", mre.Legs)
	}
	// The default exact proposal is all-on, which cannot be built: exact is rejected too, with the dependency named.
	_, err = f.matrix(t, []string{"featA", "featB"}, nil)
	mre = extremeRejection(t, err, LegAllOn, UnsatConflictsAccepted)
	if mre.Legs[LegExact] == nil || !mre.Legs[LegExact].Has(CodeUnsatisfiedDep) {
		t.Errorf("default exact over mutually exclusive switches: err = %v", err)
	}
	// Two prerequisites that disagree.
	g := matrixFixture(t, prereqFlags())
	g.in.Dependencies = []Dependency{
		{Switch: "featA", When: "on", Requires: "prereq", Is: "on"},
		{Switch: "featB", When: "on", Requires: "prereq", Is: "off"},
	}
	_, err = g.matrix(t, []string{"featA", "featB"}, &Proposal{Values: map[string]string{}})
	_ = extremeRejection(t, err, LegAllOn, UnsatConflictsPrerequisite)
}

func TestBuildMatrix_DependencyMakingExtremeUnsatisfiableIsRejected(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	on := func(sw, req string) Dependency { return Dependency{Switch: sw, When: "on", Requires: req, Is: "on"} }
	for _, tc := range []struct {
		name     string
		flags    map[string]string
		accepted []string
		deps     []Dependency
		want     map[Leg]string // rejected leg -> detail
	}{
		{"unaccepted prerequisite", prereqFlagsOff(), []string{"featA", "prereq"}, []Dependency{on("prereq", "featB")}, map[Leg]string{LegAllOn: UnsatUnacceptedPrerequisite}},
		{
			"conflict with an accepted switch", baseFlags(),
			[]string{"featA", "featB"},
			[]Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "off"}},
			map[Leg]string{LegAllOn: UnsatConflictsAccepted},
		},
		{
			"conflict between prerequisites", prereqFlags(),
			[]string{"featA", "featB"},
			[]Dependency{on("featA", "prereq"), {Switch: "featB", When: "on", Requires: "prereq", Is: "off"}},
			map[Leg]string{LegAllOn: UnsatConflictsPrerequisite},
		},
		{
			"both extremes", baseFlags(),
			[]string{"featA", "featB"},
			[]Dependency{
				{Switch: "featA", When: "on", Requires: "featB", Is: "off"},
				{Switch: "featA", When: "off", Requires: "featB", Is: "on"},
			},
			map[Leg]string{LegAllOn: UnsatConflictsAccepted, LegAllOff: UnsatConflictsAccepted},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := matrixFixture(t, tc.flags)
			f.in.Dependencies = tc.deps
			_, err := f.matrix(t, tc.accepted, &Proposal{Values: map[string]string{}})
			var mre *MatrixRejectError
			for leg, detail := range tc.want {
				mre = extremeRejection(t, err, leg, detail)
			}
			for _, leg := range []Leg{LegAllOn, LegAllOff} {
				if _, rejected := tc.want[leg]; !rejected && mre.Legs[leg] != nil {
					t.Errorf("%s was rejected: %v", leg, mre.Legs[leg])
				}
			}
		})
	}
	// Positive control: a satisfiable dependency still builds all four legs.
	f := matrixFixture(t, prereqFlags())
	f.in.Dependencies = []Dependency{on("featA", "prereq")}
	mx := f.mustMatrix(t, []string{"featA"}, nil)
	for _, l := range Legs() {
		if _, ok := mx.Leg(l); !ok {
			t.Errorf("%s was not built", l)
		}
	}
}

func TestBuildMatrix_EmptyProposalIsReleaseDefaults(t *testing.T) {
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	mx := f.mustMatrix(t, []string{"featA"}, &Proposal{Values: map[string]string{}})
	got := ids(mx)
	if got[LegExact] != got[LegReleaseDefaults] || got[LegExact] == got[LegAllOn] {
		t.Errorf("{} exact = %v, want release defaults and not all-on", got)
	}
	// A nil Exact is the factory default, all-on.
	def := f.mustMatrix(t, []string{"featA"}, nil)
	if ids(def)[LegExact] != ids(def)[LegAllOn] {
		t.Error("a nil exact is not all-on")
	}
	// Invalid inputs.
	for name, in := range map[string]MatrixInput{
		"nil accepted":      {Input: f.in},
		"duplicate":         {Input: f.in, Accepted: []string{"featA", "featA"}},
		"empty key":         {Input: f.in, Accepted: []string{""}},
		"a proposal":        {Input: func() Input { i := f.in; i.Proposal = map[string]string{}; return i }(), Accepted: []string{}},
		"nil exact values":  {Input: f.in, Accepted: []string{}, Exact: &Proposal{}},
		"long exact key":    {Input: f.in, Accepted: []string{}, Exact: &Proposal{Values: map[string]string{string(make([]byte, 2000)): "x"}}},
		"unverifiable repo": {Input: func() Input { i := f.in; i.Repo = ""; return i }(), Accepted: []string{}},
	} {
		if _, err := BuildMatrix(t.Context(), f.trees, f.ver, in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", name, err)
		}
	}
}

func TestBuildMatrix_DependencyRejectsExactLeg(t *testing.T) { // PIP-5
	t.Parallel()
	flags := baseFlags()
	flags["prereq"] = offBool
	f := matrixFixture(t, flags)
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "prereq", Is: "on"}}
	// The exact proposal sets A on without its prerequisite: it is rejected, and no closure rescues it.
	_, err := f.matrix(t, []string{"featA"}, &Proposal{Values: map[string]string{"featA": "on"}})
	var me *MatrixRejectError
	if !errors.As(err, &me) || me.Legs[LegExact] == nil || !me.Legs[LegExact].Has(CodeUnsatisfiedDep) {
		t.Fatalf("err = %v, want the exact leg rejected for an unsatisfied dependency", err)
	}
	// All-on needs the unaccepted prerequisite on, so it is rejected as an unsatisfiable extreme.
	if me.Legs[LegAllOn] == nil || !me.Legs[LegAllOn].Has(CodeUnsatisfiableExtreme) || len(me.Legs) != 2 {
		t.Errorf("rejected legs = %v, want exact and all-on", me.Legs)
	}
	// An invalid dependency rejects every built leg.
	f.in.Dependencies = []Dependency{{Switch: "nope", When: "on", Requires: "prereq", Is: "on"}}
	_, err = f.matrix(t, []string{"featA"}, nil)
	if !errors.As(err, &me) || me.Legs[LegReleaseDefaults] == nil || !me.Has(CodeInvalidDependency) {
		t.Errorf("err = %v, want invalid-dependency on the legs", err)
	}
	// Infrastructure errors are not rejections.
	f.trees.err = errors.New("boom")
	if _, err = f.matrix(t, []string{"featA"}, nil); err == nil || errors.As(err, &me) {
		t.Errorf("tree error = %v", err)
	}
}

func TestBuildMatrix_ArtifactDeniedRejectsEveryLeg(t *testing.T) { // PIP-14
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	f.ver.fn = func(ArtifactClaim) (Provenance, error) { return Provenance{}, ErrUnverifiedArtifact }
	_, err := f.matrix(t, []string{"featA"}, nil)
	var me *MatrixRejectError
	if !errors.As(err, &me) || !me.Has(CodeUnverifiedArtifact) || me.Legs[LegReleaseDefaults] == nil {
		t.Errorf("err = %v", err)
	}
}

// qualifyAll returns a result for every mandatory gate of the manifest with the conclusion.
func gateResults(m Manifest, c Conclusion, checks ...string) []Result {
	var out []Result
	for _, check := range checks {
		rev := map[string]string{"unit": sha(12), "e2e": sha(13)}[check]
		out = append(out, resultFor(m, gateRef(check, rev), 1, c))
	}
	return out
}

func TestQualifyMatrix_MixedProposalFailsWithExtremesGreenIsBlocked(t *testing.T) { // PIP-5
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	mx := f.mustMatrix(t, []string{"featA", "featB"}, &Proposal{Values: map[string]string{"featA": "on"}})
	allOn, _ := mx.Leg(LegAllOn)
	rd, _ := mx.Leg(LegReleaseDefaults)
	exact := mx.Exact()
	results := slices.Concat(
		gateResults(allOn, ConclusionSuccess, "unit", "e2e"),
		gateResults(rd, ConclusionSuccess, "unit", "e2e"),
		gateResults(exact, ConclusionSuccess, "e2e"),
		gateResults(exact, ConclusionFailure, "unit"),
	)
	q := QualifyMatrix(mx, baseEff(), results)
	if q.Verdict != VerdictBlocked {
		t.Fatalf("verdict = %s (%v), want blocked", q.Verdict, q.Reasons)
	}
	for _, r := range []string{ReasonFailingExactConfig, ReasonMixedProposalFailed} {
		if !slices.Contains(q.Reasons, r) {
			t.Errorf("reasons = %v, lack %s", q.Reasons, r)
		}
	}
	if len(q.Failing) != 1 || q.Failing[0].Manifest != exact.ID() || !slices.Equal(q.Failing[0].Legs, []Leg{LegExact}) ||
		len(q.Failing[0].Gates) != 1 || q.Failing[0].Gates[0].CheckID != "unit" {
		t.Errorf("Failing = %+v", q.Failing)
	}
	if q.Exact != exact.ID() || len(q.Legs) != 4 {
		t.Errorf("Exact = %s, legs = %d", q.Exact, len(q.Legs))
	}
}

func TestQualifyMatrix_DisjointInteractionBlocksProposedConfiguration(t *testing.T) { // PIP-10
	t.Parallel()
	// A and B each pass alone (release defaults here stand for that), but A+B, the proposal, fails.
	f := matrixFixture(t, baseFlags())
	mx := f.mustMatrix(t, []string{"featA", "featB"}, nil)
	allOn, _ := mx.Leg(LegAllOn)
	rd, _ := mx.Leg(LegReleaseDefaults)
	results := slices.Concat(
		gateResults(rd, ConclusionSuccess, "unit", "e2e"),
		gateResults(allOn, ConclusionSuccess, "unit"),
		gateResults(allOn, ConclusionFailure, "e2e"),
	)
	q := QualifyMatrix(mx, baseEff(), results)
	if q.Verdict != VerdictBlocked || !slices.Contains(q.Reasons, ReasonFailingExactConfig) || slices.Contains(q.Reasons, ReasonMixedProposalFailed) {
		t.Errorf("verdict = %s, reasons = %v", q.Verdict, q.Reasons)
	}
	if len(q.Failing) != 1 || !slices.Equal(q.Failing[0].Legs, []Leg{LegAllOn, LegExact}) {
		t.Errorf("Failing = %+v, want one configuration shared by all-on and exact", q.Failing)
	}
	// A failing extreme that is not the exact proposal is a failing configuration, and blocks.
	g := matrixFixture(t, baseFlags())
	mg := g.mustMatrix(t, []string{"featA", "featB"}, &Proposal{Values: map[string]string{"featA": "on"}})
	on, _ := mg.Leg(LegAllOn)
	rg, _ := mg.Leg(LegReleaseDefaults)
	res := slices.Concat(
		gateResults(mg.Exact(), ConclusionSuccess, "unit", "e2e"),
		gateResults(rg, ConclusionSuccess, "unit", "e2e"),
		gateResults(on, ConclusionFailure, "unit"),
		gateResults(on, ConclusionSuccess, "e2e"),
	)
	qg := QualifyMatrix(mg, baseEff(), res)
	if qg.Verdict != VerdictBlocked || !slices.Contains(qg.Reasons, ReasonFailingConfiguration) || slices.Contains(qg.Reasons, ReasonFailingExactConfig) {
		t.Errorf("verdict = %s, reasons = %v", qg.Verdict, qg.Reasons)
	}
}

func TestQualifyMatrix_SharedEvidence(t *testing.T) { // PIP-5
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	mx := f.mustMatrix(t, []string{}, nil)
	m := mx.Exact()
	q := QualifyMatrix(mx, baseEff(), nil)
	if q.Verdict != VerdictPending {
		t.Errorf("verdict = %s, want pending", q.Verdict)
	}
	q = QualifyMatrix(mx, baseEff(), gateResults(m, ConclusionSuccess, "unit", "e2e"))
	if q.Verdict != VerdictQualified || len(q.Legs) != 4 {
		t.Fatalf("verdict = %s, legs = %d", q.Verdict, len(q.Legs))
	}
	for _, l := range q.Legs {
		if l.Manifest != m.ID() || l.Q.Verdict != VerdictQualified {
			t.Errorf("leg %s = %+v", l.Leg, l)
		}
	}
	// A result for a leg of another configuration does not count here.
	g := matrixFixture(t, baseFlags())
	mg := g.mustMatrix(t, []string{"featA"}, nil)
	other, _ := mg.Leg(LegAllOn)
	wrong := gateResults(other, ConclusionSuccess, "unit", "e2e")
	for i := range wrong {
		wrong[i].Manifest = mg.Exact().ID()
	}
	if QualifyMatrix(mg, baseEff(), wrong).Verdict == VerdictQualified {
		t.Error("a result recorded for another configuration qualified")
	}
}

// BuildMatrix rejects an unsatisfiable extreme, so such a matrix only comes from stored rows through MatrixOf. It
// must block, or a dropped leg would qualify.
func TestQualifyMatrix_UnsatisfiableExtremeBlocks(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	f := matrixFixture(t, prereqFlags())
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "prereq", Is: "on"}}
	built := f.mustMatrix(t, []string{"featA"}, nil)
	legOf := func(l Leg) Manifest {
		t.Helper()
		m, ok := built.Leg(l)
		if !ok {
			t.Fatalf("%s is not built", l)
		}
		return m
	}
	mx, err := MatrixOf(map[Leg]Manifest{
		LegReleaseDefaults: legOf(LegReleaseDefaults), LegAllOff: legOf(LegAllOff), LegExact: legOf(LegExact),
	}, map[Leg][]string{LegAllOn: {UnsatConflictsAccepted}})
	if err != nil {
		t.Fatalf("MatrixOf: %v", err)
	}
	var results []Result
	for _, m := range mx.Manifests() {
		results = append(results, gateResults(m, ConclusionSuccess, "unit", "e2e")...)
	}
	q := QualifyMatrix(mx, baseEff(), results)
	if q.Verdict != VerdictBlocked || !slices.Contains(q.Reasons, ReasonUnsatisfiableExtreme) {
		t.Errorf("verdict = %s, reasons = %v", q.Verdict, q.Reasons)
	}
	for _, l := range q.Legs {
		if l.Leg == LegAllOn && (l.Manifest != "" || len(l.Unsatisfiable) == 0 || l.Q.Verdict != "") {
			t.Errorf("all-on = %+v", l)
		}
	}
	// Without results the verdict is still blocked, not pending.
	if got := QualifyMatrix(mx, baseEff(), nil); got.Verdict != VerdictBlocked {
		t.Errorf("no results: verdict = %s, want blocked", got.Verdict)
	}
	// An error still wins over the block.
	if got := QualifyMatrix(mx, nil, nil); got.Verdict != VerdictError || !slices.Contains(got.Reasons, ReasonPolicyMismatch) {
		t.Errorf("policy mismatch: %s %v", got.Verdict, got.Reasons)
	}
}

func TestQualifyMatrix_PolicyMismatchAndNoGates(t *testing.T) { // PIP-14
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	mx := f.mustMatrix(t, []string{"featA"}, nil)
	if q := QualifyMatrix(mx, nil, nil); q.Verdict != VerdictError || !slices.Contains(q.Reasons, ReasonPolicyMismatch) {
		t.Errorf("nil policy: %s %v", q.Verdict, q.Reasons)
	}
	g := matrixFixture(t, baseFlags())
	g.in.Policy = effOf(sha(10), sha(11), union("lint", sha(14), false))
	mg := g.mustMatrix(t, []string{"featA"}, nil)
	if q := QualifyMatrix(mg, g.in.Policy, nil); q.Verdict != VerdictBlocked || !slices.Contains(q.Reasons, ReasonNoUnionGates) {
		t.Errorf("no union gates: %s %v", q.Verdict, q.Reasons)
	}
	// A malformed result is an error for the whole matrix.
	bad := gateResults(mx.Exact(), ConclusionSuccess, "unit")
	bad[0].Evidence = ""
	if q := QualifyMatrix(mx, baseEff(), bad); q.Verdict != VerdictError {
		t.Errorf("malformed result: %s", q.Verdict)
	}
}

func TestMatrixOf_RejectsInconsistentLegs(t *testing.T) {
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	mx := f.mustMatrix(t, []string{"featA", "featB"}, nil)
	legs := func() map[Leg]Manifest {
		out := map[Leg]Manifest{}
		for _, l := range Legs() {
			out[l], _ = mx.Leg(l)
		}
		return out
	}
	if got, err := MatrixOf(legs(), nil); err != nil || ids(got)[LegExact] != ids(mx)[LegExact] {
		t.Fatalf("MatrixOf of a good set = %v", err)
	}
	foreign := matrixFixture(t, baseFlags())
	foreign.in.ArtifactDigest = digest2
	fm := foreign.mustMatrix(t, []string{"featA"}, nil)
	otherPolicy := matrixFixture(t, baseFlags())
	otherPolicy.in.Policy = effOf(sha(10), sha(11), union("unit", sha(12), true))
	pm := otherPolicy.mustMatrix(t, []string{"featA"}, nil)
	otherFlags := matrixFixture(t, map[string]string{"featA": offBool})
	om := otherFlags.mustMatrix(t, []string{"featA"}, nil)
	withDeps := matrixFixture(t, baseFlags())
	withDeps.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "on"}}
	dm := withDeps.mustMatrix(t, []string{"featA", "featB"}, &Proposal{Values: map[string]string{"featA": "on", "featB": "on"}})
	allOn, _ := mx.Leg(LegAllOn)

	tests := map[string]func(map[Leg]Manifest, map[Leg][]string){
		"missing exact":            func(l map[Leg]Manifest, _ map[Leg][]string) { delete(l, LegExact) },
		"missing release defaults": func(l map[Leg]Manifest, _ map[Leg][]string) { delete(l, LegReleaseDefaults) },
		"all-on neither":           func(l map[Leg]Manifest, _ map[Leg][]string) { delete(l, LegAllOn) },
		"all-off neither":          func(l map[Leg]Manifest, _ map[Leg][]string) { delete(l, LegAllOff) },
		"built and unsat":          func(_ map[Leg]Manifest, u map[Leg][]string) { u[LegAllOn] = []string{UnsatConflictsAccepted} },
		"unsat without code": func(l map[Leg]Manifest, u map[Leg][]string) {
			delete(l, LegAllOn)
			u[LegAllOn] = nil
		},
		"unsat exact": func(l map[Leg]Manifest, u map[Leg][]string) {
			delete(l, LegExact)
			u[LegExact] = []string{"x"}
		},
		"unknown leg":                           func(l map[Leg]Manifest, _ map[Leg][]string) { l["bogus"] = allOn },
		"another artifact":                      func(l map[Leg]Manifest, _ map[Leg][]string) { l[LegAllOn], _ = fm.Leg(LegAllOn) },
		"another policy":                        func(l map[Leg]Manifest, _ map[Leg][]string) { l[LegAllOn], _ = pm.Leg(LegAllOn) },
		"another flag set":                      func(l map[Leg]Manifest, _ map[Leg][]string) { l[LegAllOn], _ = om.Leg(LegAllOn) },
		"another dependencies":                  func(l map[Leg]Manifest, _ map[Leg][]string) { l[LegAllOn] = dm.Exact() },
		"release defaults are not the defaults": func(l map[Leg]Manifest, _ map[Leg][]string) { l[LegReleaseDefaults] = allOn },
		"zero manifest":                         func(l map[Leg]Manifest, _ map[Leg][]string) { l[LegAllOff] = Manifest{} },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, u := legs(), map[Leg][]string{}
			mut(l, u)
			if _, err := MatrixOf(l, u); !errors.Is(err, ErrInvalidInput) {
				t.Errorf("err = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestBuildMatrix_ExactRejectsUnacceptedSwitchOn(t *testing.T) { // PIP-3, PIP-5, SEC-11
	t.Parallel()
	flags := baseFlags()
	flags["alwaysOn"] = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`
	f := matrixFixture(t, flags)
	exact := func(values map[string]string) error {
		_, err := f.matrix(t, []string{"featA"}, &Proposal{Values: values})
		return err
	}
	// featB is not accepted: turning it on is rejected on the exact leg alone, and no other leg is.
	err := exact(map[string]string{"featA": "on", "featB": "on"})
	var me *MatrixRejectError
	if !errors.As(err, &me) || me.Legs[LegExact] == nil || !me.Legs[LegExact].Has(CodeUnacceptedSwitch) || len(me.Legs) != 1 {
		t.Fatalf("err = %v, want only the exact leg rejected as unaccepted-switch", err)
	}
	if got := me.Legs[LegExact].Reasons[0].Key; got != "featB" {
		t.Errorf("reason key = %q", got)
	}
	// A non-member switch fixed to its release default (even when that is on) or to off is accepted.
	for name, values := range map[string]map[string]string{
		"off":              {"featA": "on", "featB": "off"},
		"default":          {"featA": "on", "alwaysOn": "on"},
		"default off name": {"featA": "on", "featB": "off", "alwaysOn": "on"},
	} {
		if perr := exact(values); perr != nil {
			t.Errorf("%s: %v", name, perr)
		}
	}
	// An unknown key or variant is the build's own rejection, not this one.
	err = exact(map[string]string{"featA": "on", "nope": "on"})
	if !errors.As(err, &me) || !me.Has(CodeUnknownFlag) || me.Has(CodeUnacceptedSwitch) {
		t.Errorf("unknown key: err = %v", err)
	}
}

func TestBuildMatrix_DependencyNeverExemptsUnacceptedSwitch(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	f := matrixFixture(t, baseFlags())
	f.in.Dependencies = []Dependency{{Switch: "featA", When: "on", Requires: "featB", Is: "on"}}
	reject := func(values map[string]string) {
		t.Helper()
		_, err := f.matrix(t, []string{"featA"}, &Proposal{Values: values})
		var me *MatrixRejectError
		if !errors.As(err, &me) || me.Legs[LegExact] == nil || !me.Legs[LegExact].Has(CodeUnacceptedSwitch) {
			t.Fatalf("values %v: err = %v, want the exact leg rejected as unaccepted-switch", values, err)
		}
		if got := me.Legs[LegExact].Reasons[0].Key; got != "featB" {
			t.Errorf("reason key = %q", got)
		}
	}
	// A dormant dependency (featA is off in the exact values) and a firing one both leave featB on unaccepted.
	reject(map[string]string{"featB": "on"})
	reject(map[string]string{"featA": "on", "featB": "on"})
}

func TestBuildMatrix_TargetedDefaultDoesNotExemptUnacceptedSwitch(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	targeted := `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on",` +
		`"targeting":{"if":[{"==":[{"var":"user"},"x"]},"off","off"]}}`
	flags := baseFlags()
	flags["tgt2"] = targeted
	flags["plain"] = onDefaultBool
	f := matrixFixture(t, flags)
	_, err := f.matrix(t, []string{"featA"}, &Proposal{Values: map[string]string{"featA": "on", "tgt2": "on"}})
	var me *MatrixRejectError
	if !errors.As(err, &me) || me.Legs[LegExact] == nil || !me.Legs[LegExact].Has(CodeUnacceptedSwitch) {
		t.Fatalf("targeted default: err = %v, want unaccepted-switch", err)
	}
	// Positive control: an untargeted default equal to the value builds.
	if _, err := f.matrix(t, []string{"featA"}, &Proposal{Values: map[string]string{"featA": "on", "plain": "on"}}); err != nil {
		t.Errorf("untargeted default: %v", err)
	}
}

func TestBuildMatrix_ClosureNeverTurnsOnUnacceptedSwitch(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	flags := baseFlags()
	flags["featC"] = offBool
	flags["bee"] = offBool
	f := matrixFixture(t, flags)
	f.in.Dependencies = []Dependency{{Switch: "featC", When: "on", Requires: "bee", Is: "on"}}
	_, err := f.matrix(t, []string{"featC"}, &Proposal{Values: map[string]string{}})
	mre := extremeRejection(t, err, LegAllOn, UnsatUnacceptedPrerequisite)
	if len(mre.Legs) != 1 {
		t.Errorf("rejected legs = %v, want only all-on", mre.Legs)
	}
	// Positive control: with an untargeted default of on, the closure leaves it as it is and all-on closes.
	flags["bee"] = onDefaultBool
	g := matrixFixture(t, flags)
	g.in.Dependencies = f.in.Dependencies
	m2 := g.mustMatrix(t, []string{"featC"}, &Proposal{Values: map[string]string{}})
	if _, ok := m2.Leg(LegAllOn); !ok {
		t.Errorf("all-on unsatisfiable: %v", m2.Unsatisfiable(LegAllOn))
	}
}

func TestBuildMatrix_ClosureGuardDenials(t *testing.T) { // PIP-5, SEC-11
	t.Parallel()
	targeted := `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on",` +
		`"targeting":{"if":[{"==":[{"var":"user"},"x"]},"off","off"]}}`
	for _, tc := range []struct {
		name     string
		dep      Dependency
		bee      string
		leg      Leg
		wantLeg  bool // the leg builds
		trigger  string
		otherLeg Leg
	}{
		// The dependency fires when featC is off, so the all-off leg needs bee on: it is unaccepted and not exempt.
		// featC defaults on, so the release defaults and the exact leg are fine and only all-off fires the dependency.
		{"all-off needs an unaccepted switch on", Dependency{Switch: "featC", When: "off", Requires: "bee", Is: "on"}, offBool, LegAllOff, false, onDefaultBool, LegAllOn},
		// A targeted flag whose default equals the required variant is not an exemption either.
		{"targeted prerequisite", Dependency{Switch: "featC", When: "on", Requires: "bee", Is: "on"}, targeted, LegAllOn, false, offBool, LegAllOff},
		// Positive control: an untargeted release default equal to the required variant is exempt.
		{"untargeted default is exempt", Dependency{Switch: "featC", When: "on", Requires: "bee", Is: "on"}, onDefaultBool, LegAllOn, true, offBool, LegAllOff},
		{"untargeted default is exempt, all-off", Dependency{Switch: "featC", When: "off", Requires: "bee", Is: "on"}, onDefaultBool, LegAllOff, true, onDefaultBool, LegAllOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			flags := baseFlags()
			flags["featC"] = tc.trigger
			flags["bee"] = tc.bee
			f := matrixFixture(t, flags)
			f.in.Dependencies = []Dependency{tc.dep}
			mx, err := f.matrix(t, []string{"featC"}, &Proposal{Values: map[string]string{}})
			if !tc.wantLeg {
				mre := extremeRejection(t, err, tc.leg, UnsatUnacceptedPrerequisite)
				if mre.Legs[tc.otherLeg] != nil || len(mre.Legs) != 1 {
					t.Errorf("rejected legs = %v, want only %v", mre.Legs, tc.leg)
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildMatrix: %v", err)
			}
			for _, l := range []Leg{tc.leg, tc.otherLeg} {
				if _, ok := mx.Leg(l); !ok {
					t.Errorf("leg %v is not built", l)
				}
			}
		})
	}
}

func TestQualifyMatrix_EmptyMatrixIsError(t *testing.T) { // PIP-5
	t.Parallel()
	q := QualifyMatrix(Matrix{}, baseEff(), nil)
	if q.Verdict != VerdictError || !slices.Contains(q.Reasons, ReasonInvalidManifest) {
		t.Errorf("empty matrix: %s %v", q.Verdict, q.Reasons)
	}
}

func TestBuildMatrix_SwitchVariants(t *testing.T) { // FLG-3
	t.Parallel()
	flags := baseFlags()
	flags["inverted"] = `{"state":"ENABLED","variants":{"on":false,"off":true},"defaultVariant":"on"}`
	f := matrixFixture(t, flags)
	mx := f.mustMatrix(t, []string{"featA", "inverted"}, nil)
	want := map[string]OnOff{"featA": {On: "on", Off: "off"}, "inverted": {On: "off", Off: "on"}}
	if diff := cmp.Diff(want, mx.SwitchVariants()); diff != "" {
		t.Errorf("SwitchVariants (-want +got):\n%s", diff)
	}
}

// onDefaultBool is a boolean switch whose untargeted release default is on.
const onDefaultBool = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`

func TestSwitchOnOff(t *testing.T) { // PIP-3
	t.Parallel()
	tests := []struct {
		name         string
		files        map[string]string
		wantOn, want string
		ok           bool
	}{
		{name: "one true and one false", files: map[string]string{flagsPath: flagdDoc(map[string]string{"k": `{"state":"ENABLED","variants":{"yes":true,"no":false},"defaultVariant":"no"}`})}, wantOn: "yes", want: "no", ok: true},
		{name: "two true variants", files: map[string]string{flagsPath: flagdDoc(map[string]string{"k": `{"state":"ENABLED","variants":{"a":true,"b":true,"c":false},"defaultVariant":"c"}`})}},
		{name: "one variant only", files: map[string]string{flagsPath: flagdDoc(map[string]string{"k": `{"state":"ENABLED","variants":{"on":true},"defaultVariant":"on"}`})}},
		{name: "non-boolean", files: map[string]string{flagsPath: flagdDoc(map[string]string{"k": `{"state":"ENABLED","variants":{"a":"x","b":"y"},"defaultVariant":"a"}`})}},
		{name: "conflicting definitions", files: map[string]string{
			flagsPath:                flagdDoc(map[string]string{"k": offBool}),
			"other/flags.flagd.json": flagdDoc(map[string]string{"k": `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`}),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			set, err := switches.Detect(t.Context(), mkTree(t, tt.files), switches.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			on, off, ok := SwitchOnOff(set.Switches["k"])
			if ok != tt.ok || on != tt.wantOn || off != tt.want {
				t.Errorf("SwitchOnOff = %q, %q, %v; want %q, %q, %v", on, off, ok, tt.wantOn, tt.want, tt.ok)
			}
		})
	}
}
