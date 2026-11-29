// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package innerloop_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/innerloop"
)

func TestRecipe_Validate(t *testing.T) { // AGT-8
	t.Parallel()
	if err := goodRecipe().Validate(); err != nil {
		t.Fatal(err)
	}
	many := goodRecipe()
	many.Steps = nil
	for range 33 {
		many.Steps = append(many.Steps, innerloop.Step{Phase: innerloop.PhaseBuild, Command: "make"})
	}
	tests := map[string]func(*innerloop.Recipe){
		"no steps":         func(r *innerloop.Recipe) { r.Steps = nil },
		"too many steps":   func(r *innerloop.Recipe) { r.Steps = many.Steps },
		"newline":          func(r *innerloop.Recipe) { r.Steps[0].Command = "a\nb" },
		"control":          func(r *innerloop.Recipe) { r.Steps[0].Command = "a\x1bb" },
		"empty command":    func(r *innerloop.Recipe) { r.Steps[0].Command = "" },
		"long command":     func(r *innerloop.Recipe) { r.Steps[0].Command = strings.Repeat("a", 1025) },
		"bad phase":        func(r *innerloop.Recipe) { r.Steps[0].Phase = "deploy" },
		"bad source":       func(r *innerloop.Recipe) { r.Source = "guess" },
		"bad branch":       func(r *innerloop.Recipe) { r.Branch = "a..b" },
		"flag-like branch": func(r *innerloop.Recipe) { r.Branch = "-x" },
		"long branch":      func(r *innerloop.Recipe) { r.Branch = strings.Repeat("a", 256) },
		"empty repo":       func(r *innerloop.Recipe) { r.Repo = "" },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := goodRecipe()
			r.Steps = append([]innerloop.Step(nil), r.Steps...)
			mut(&r)
			if err := r.Validate(); !errors.Is(err, innerloop.ErrInvalid) {
				t.Errorf("err = %v", err)
			}
		})
	}
	if d := goodRecipe().Digest(); len(d) != 64 {
		t.Errorf("digest = %q", d)
	}
	other := goodRecipe()
	other.Steps[1].Command = "make test-all"
	if other.Digest() == goodRecipe().Digest() {
		t.Error("two recipes share a digest")
	}
}

func testAcceptRequiresReproducedRecentGreen(t *testing.T, mk storeMaker) {
	t.Helper()
	denials := map[string]struct {
		cfg   innerloop.Config
		setup func(r *rig, d string) innerloop.Reproduction
	}{
		"not green": {setup: func(r *rig, d string) innerloop.Reproduction { return r.repro(d, sha2Hex, "run-9") }},
		"a stale green": {
			cfg: innerloop.Config{MaxGreenAge: 2 * time.Hour},
			setup: func(r *rig, d string) innerloop.Reproduction {
				r.green(sha1Hex, "run-1")
				r.advance(3 * time.Hour)
				return r.repro(d, sha1Hex, "run-1")
			},
		},
		"a green run for another SHA": {setup: func(r *rig, d string) innerloop.Reproduction {
			g := r.green(sha1Hex, "run-1")
			g.SHA = sha2Hex
			r.ci.green[sha1Hex] = g // the CI result for the asked SHA names another SHA
			return r.repro(d, sha1Hex, "run-1")
		}},
		"a reproduction SHA that differs from the green": {setup: func(r *rig, d string) innerloop.Reproduction {
			r.green(sha1Hex, "run-1")
			r.green(sha2Hex, "run-2")
			return r.repro(d, sha2Hex, "run-1")
		}},
		"a different CI run on the same SHA": {setup: func(r *rig, d string) innerloop.Reproduction {
			r.green(sha1Hex, "run-1")
			return r.repro(d, sha1Hex, "run-OTHER")
		}},
		"a branch mismatch": {setup: func(r *rig, d string) innerloop.Reproduction {
			g := r.green(sha1Hex, "run-1")
			g.Branch = "feature/x"
			r.ci.set(g)
			return r.repro(d, sha1Hex, "run-1")
		}},
		"a digest mismatch": {setup: func(r *rig, _ string) innerloop.Reproduction {
			r.green(sha1Hex, "run-1")
			return r.repro(strings.Repeat("0", 64), sha1Hex, "run-1")
		}},
		"a reproduction of another recipe": {setup: func(r *rig, _ string) innerloop.Reproduction {
			r.green(sha1Hex, "run-1")
			rp := r.repro(strings.Repeat("1", 64), sha1Hex, "run-1")
			return rp
		}},
		"a failed reproduction": {setup: func(r *rig, d string) innerloop.Reproduction {
			r.green(sha1Hex, "run-1")
			rp := r.repro(d, sha1Hex, "run-1")
			rp.Passed = false
			return rp
		}},
		"a green run completed in the future": {setup: func(r *rig, d string) innerloop.Reproduction {
			g := r.green(sha1Hex, "run-1")
			g.CompletedAt = r.clock().Add(time.Hour)
			r.ci.set(g)
			return r.repro(d, sha1Hex, "run-1")
		}},
	}
	for name, tc := range denials {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, mk, tc.cfg)
			d := r.propose()
			repro := tc.setup(r, d)
			digestArg := d
			if name == "a digest mismatch" {
				digestArg = strings.Repeat("0", 64)
			}
			err := r.svc.Accept(t.Context(), testRepo, digestArg, repro)
			if !errors.Is(err, innerloop.ErrNotAccepted) {
				t.Fatalf("Accept = %v, want ErrNotAccepted", err)
			}
			g, gerr := r.svc.ForCoder(t.Context(), testRepo)
			if gerr != nil || g.Mode != innerloop.ModeCI {
				t.Errorf("ForCoder after a refused accept = %+v, %v", g, gerr)
			}
			if n := len(r.entries()); n != 1 {
				t.Errorf("%d audit entries, want only the proposal", n)
			}
			// The record is unchanged: the proper evidence still accepts it.
			r.green(sha1Hex, "run-1")
			r2 := r.repro(d, sha1Hex, "run-1")
			if err = r.svc.Accept(t.Context(), testRepo, d, r2); err != nil {
				t.Errorf("the record changed by a refused accept: %v", err)
			}
		})
	}
	t.Run("accepting twice", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, mk, innerloop.Config{})
		d := r.accept()
		if err := r.svc.Accept(t.Context(), testRepo, d, r.repro(d, sha1Hex, "run-1")); !errors.Is(err, innerloop.ErrNotAccepted) {
			t.Errorf("second Accept = %v", err)
		}
		if g, _ := r.svc.ForCoder(t.Context(), testRepo); g.Generation != 1 {
			t.Errorf("generation = %d", g.Generation)
		}
	})
	t.Run("nothing proposed", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, mk, innerloop.Config{})
		r.green(sha1Hex, "run-1")
		if err := r.svc.Accept(t.Context(), testRepo, strings.Repeat("a", 64), r.repro(strings.Repeat("a", 64), sha1Hex, "run-1")); !errors.Is(err, innerloop.ErrNotAccepted) {
			t.Errorf("Accept = %v", err)
		}
	})
	t.Run("a recent green accepts", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, mk, innerloop.Config{MaxGreenAge: 2 * time.Hour})
		d := r.accept()
		g, err := r.svc.ForCoder(t.Context(), testRepo)
		if err != nil || g.Mode != innerloop.ModeRecipe || g.Digest != d || g.Generation != 1 || g.Recipe == nil {
			t.Fatalf("ForCoder = %+v, %v", g, err)
		}
		if diff := cmp.Diff(goodRecipe(), *g.Recipe); diff != "" {
			t.Errorf("recipe (-want +got):\n%s", diff)
		}
	})
}

func TestAccept_RequiresReproducedRecentGreen(t *testing.T) { // AGT-8
	t.Parallel()
	testAcceptRequiresReproducedRecentGreen(t, memStore)
}

// moveCase interleaves a change between Accept's first read and its commit, at the CI read. a is the digest of the
// recipe proposed before Accept.
type moveCase struct {
	name string
	// during runs inside the CI read.
	during func(r *rig, a string)
	// want checks what the interleaved operation left.
	want func(r *rig, a string)
}

func otherRecipe() innerloop.Recipe {
	other := goodRecipe()
	other.Steps = []innerloop.Step{{Phase: innerloop.PhaseTest, Command: "make other-test"}}
	return other
}

func (r *rig) entryTargets() []string {
	var out []string
	es := r.entries()
	for i := range es {
		out = append(out, es[i].Target)
	}
	return out
}

func (r *rig) wantCI(wantTargets ...string) {
	r.t.Helper()
	g, err := r.svc.ForCoder(r.t.Context(), testRepo)
	if err != nil || g.Mode != innerloop.ModeCI || g.Generation != 0 {
		r.t.Errorf("ForCoder = %+v, %v, want CI at generation 0", g, err)
	}
	if diff := cmp.Diff(wantTargets, r.entryTargets()); diff != "" {
		r.t.Errorf("audit targets (-want +got):\n%s", diff)
	}
}

func moveCases() []moveCase {
	propose := func(r *rig, rc innerloop.Recipe) {
		if _, err := r.svc.Propose(r.t.Context(), rc); err != nil {
			r.t.Error(err)
		}
	}
	return []moveCase{
		{
			name:   "a different recipe is proposed",
			during: func(r *rig, _ string) { propose(r, otherRecipe()) },
			want: func(r *rig, a string) {
				r.t.Helper()
				r.wantCI("recipe:proposed", "recipe:proposed")
				if got := r.entries()[1].Attrs["digest"]; got == a {
					r.t.Errorf("the stored recipe is still %s", got)
				}
			},
		},
		{
			name:   "a different recipe is proposed and then the original again",
			during: func(r *rig, _ string) { propose(r, otherRecipe()); propose(r, goodRecipe()) },
			want: func(r *rig, a string) {
				r.t.Helper()
				r.wantCI("recipe:proposed", "recipe:proposed", "recipe:proposed")
				if got := r.entries()[2].Attrs["digest"]; got != a {
					r.t.Errorf("the stored digest = %s, want the original %s again", got, a)
				}
			},
		},
		{
			name: "a second accept succeeds",
			during: func(r *rig, a string) {
				r.green(sha2Hex, "run-2")
				if err := r.svc.Accept(r.t.Context(), testRepo, a, r.repro(a, sha2Hex, "run-2")); err != nil {
					r.t.Errorf("the interleaved Accept = %v", err)
				}
			},
			want: func(r *rig, a string) {
				r.t.Helper()
				g, err := r.svc.ForCoder(r.t.Context(), testRepo)
				if err != nil || g.Mode != innerloop.ModeRecipe || g.Digest != a || g.Generation != 1 {
					r.t.Errorf("ForCoder = %+v, %v, want the recipe at generation 1", g, err)
				}
				if diff := cmp.Diff([]string{"recipe:proposed", "recipe:accepted"}, r.entryTargets()); diff != "" {
					r.t.Errorf("audit targets (-want +got):\n%s", diff)
				}
				if acc := r.entries()[1].Attrs; acc["sha"] != sha2Hex || acc["run_ref"] != "run-2" || acc["generation"] != "1" {
					r.t.Errorf("the accepted evidence = %v, want the interleaved Accept's (run-2 at %s, generation 1)", acc, sha2Hex)
				}
			},
		},
	}
}

// testAcceptRefusedWhenRecordMovesDuringGreen checks that Accept refuses when the record moved while it read CI, and
// leaves exactly what the interleaved operation made.
func testAcceptRefusedWhenRecordMovesDuringGreen(t *testing.T, mk storeMaker) {
	t.Helper()
	for _, tt := range moveCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, mk, innerloop.Config{})
			a := r.propose()
			r.green(sha1Hex, "run-1")
			fired := false
			r.ci.setOnGreen(func() {
				if fired {
					return // the interleaved operation's own CI read
				}
				fired = true
				tt.during(r, a)
			})
			err := r.svc.Accept(t.Context(), testRepo, a, r.repro(a, sha1Hex, "run-1"))
			if !errors.Is(err, innerloop.ErrNotAccepted) {
				t.Fatalf("Accept = %v, want ErrNotAccepted", err)
			}
			if !fired {
				t.Fatal("the CI read never ran")
			}
			tt.want(r, a)
			es := r.entries()
			for i := range es {
				if es[i].Target == "recipe:accepted" && es[i].Attrs["session"] == "sess-1" && es[i].Attrs["sha"] == sha1Hex {
					t.Errorf("the refused Accept wrote an accept entry: %+v", es[i])
				}
			}
		})
	}
}

func TestAccept_RefusedWhenRecordMovesDuringGreen(t *testing.T) { // AGT-8, SEC-11
	t.Parallel()
	testAcceptRefusedWhenRecordMovesDuringGreen(t, memStore)
}

func testProposeRecordedOnce(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk, innerloop.Config{})
	d := r.propose()
	if d2 := r.propose(); d2 != d {
		t.Errorf("digests %s, %s", d, d2)
	}
	es := r.entries()
	if len(es) != 1 {
		t.Fatalf("%d entries after proposing twice", len(es))
	}
	e := es[0]
	if e.Target != "recipe:proposed" || e.Action != audit.ActionStateTransition || e.Actor != (audit.Actor{Kind: audit.ActorFactory, ID: identity}) ||
		e.TemplateVersion != build || e.Subject != (audit.Subject{Kind: audit.SubjectRepo, Repo: string(testRepo), ID: testBranch}) {
		t.Errorf("entry = %+v", e)
	}
	if diff := cmp.Diff(map[string]string{"digest": d, "generation": "0"}, e.Attrs); diff != "" {
		t.Errorf("attrs (-want +got):\n%s", diff)
	}
	// A changed proposal replaces a pending one, and an accepted recipe blocks a new proposal.
	other := goodRecipe()
	other.Steps = []innerloop.Step{{Phase: innerloop.PhaseTest, Command: "go test ./..."}}
	d3, err := r.svc.Propose(t.Context(), other)
	if err != nil || d3 == d {
		t.Fatalf("Propose(other) = %q, %v", d3, err)
	}
	r.green(sha1Hex, "run-1")
	if err = r.svc.Accept(t.Context(), testRepo, d3, r.repro(d3, sha1Hex, "run-1")); err != nil {
		t.Fatal(err)
	}
	if _, err = r.svc.Propose(t.Context(), goodRecipe()); !errors.Is(err, innerloop.ErrExists) {
		t.Errorf("Propose over an accepted recipe = %v", err)
	}
	if _, err = r.svc.Propose(t.Context(), innerloop.Recipe{}); !errors.Is(err, innerloop.ErrInvalid) {
		t.Errorf("Propose(invalid) = %v", err)
	}
}

func TestPropose_RecordedOnce(t *testing.T) { // AGT-8
	t.Parallel()
	testProposeRecordedOnce(t, memStore)
}

func testFlagFallsBackToCI(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk, innerloop.Config{})
	d := r.accept()
	if g, _ := r.svc.ForCoder(t.Context(), testRepo); g.Mode != innerloop.ModeRecipe {
		t.Fatalf("mode = %s", g.Mode)
	}
	if err := r.svc.Flag(t.Context(), testRepo, d, 1, "the setup step needs a package that is gone"); err != nil {
		t.Fatal(err)
	}
	g, err := r.svc.ForCoder(t.Context(), testRepo)
	if err != nil || g.Mode != innerloop.ModeCI || g.Recipe != nil {
		t.Fatalf("ForCoder after a flag = %+v, %v", g, err)
	}
	for name, f := range map[string]func() error{
		"a reason with a newline": func() error { return r.svc.Flag(t.Context(), testRepo, d, 1, "a\nb") },
		"an empty reason":         func() error { return r.svc.Flag(t.Context(), testRepo, d, 1, "") },
		"a long reason":           func() error { return r.svc.Flag(t.Context(), testRepo, d, 1, strings.Repeat("a", 513)) },
	} {
		if ferr := f(); !errors.Is(ferr, innerloop.ErrInvalid) {
			t.Errorf("%s: err = %v", name, ferr)
		}
	}
	// Audit: proposed, accepted, flagged.
	es := r.entries()
	var targets []string
	for i := range es {
		targets = append(targets, es[i].Target)
	}
	if diff := cmp.Diff([]string{"recipe:proposed", "recipe:accepted", "recipe:flagged"}, targets); diff != "" {
		t.Errorf("targets (-want +got):\n%s", diff)
	}
	acc := es[1].Attrs
	want := map[string]string{"digest": d, "generation": "1", "sha": sha1Hex, "run_ref": "run-1", "session": "sess-1"}
	if diff := cmp.Diff(want, acc); diff != "" {
		t.Errorf("accepted attrs (-want +got):\n%s", diff)
	}
	// A flagged recipe can be proposed again.
	if _, err = r.svc.Propose(t.Context(), goodRecipe()); err != nil {
		t.Errorf("Propose after a flag: %v", err)
	}
}

func TestFlag_FallsBackToCI(t *testing.T) { // AGT-8
	t.Parallel()
	testFlagFallsBackToCI(t, memStore)
}

func testFlagStaleGeneration(t *testing.T, mk storeMaker) {
	t.Helper()
	r := newRig(t, mk, innerloop.Config{})
	d := r.accept() // generation 1
	if err := r.svc.Flag(t.Context(), testRepo, d, 1, "broke"); err != nil {
		t.Fatal(err)
	}
	if d2 := r.propose(); d2 != d { // identical bytes
		t.Fatalf("digest changed: %s, %s", d, d2)
	}
	if err := r.svc.Accept(t.Context(), testRepo, d, r.repro(d, sha1Hex, "run-1")); err != nil { // generation 2
		t.Fatal(err)
	}
	g, _ := r.svc.ForCoder(t.Context(), testRepo)
	if g.Generation != 2 || g.Mode != innerloop.ModeRecipe {
		t.Fatalf("guidance = %+v", g)
	}
	before := len(r.entries())
	if err := r.svc.Flag(t.Context(), testRepo, d, 1, "late report about the first generation"); !errors.Is(err, innerloop.ErrStale) {
		t.Fatalf("Flag(G1) = %v, want ErrStale", err)
	}
	if g, _ = r.svc.ForCoder(t.Context(), testRepo); g.Mode != innerloop.ModeRecipe || g.Generation != 2 {
		t.Errorf("the replacement was flagged: %+v", g)
	}
	if len(r.entries()) != before {
		t.Error("a stale flag wrote an audit entry")
	}
	if err := r.svc.Flag(t.Context(), testRepo, strings.Repeat("0", 64), 2, "wrong digest"); !errors.Is(err, innerloop.ErrStale) {
		t.Errorf("Flag(wrong digest) = %v", err)
	}
	if err := r.svc.Flag(t.Context(), testRepo, d, 2, "real"); err != nil {
		t.Errorf("Flag(G2) = %v", err)
	}
}

func TestFlag_StaleGenerationCannotFlagReplacement(t *testing.T) { // AGT-8
	t.Parallel()
	testFlagStaleGeneration(t, memStore)
}

func TestForCoder_NoRecipeIsCI(t *testing.T) { // AGT-8
	t.Parallel()
	r := newRig(t, memStore, innerloop.Config{})
	g, err := r.svc.ForCoder(t.Context(), testRepo)
	if err != nil || g.Mode != innerloop.ModeCI || g.Recipe != nil || g.Digest != "" {
		t.Errorf("no recipe: %+v, %v", g, err)
	}
	r.propose()
	if g, err = r.svc.ForCoder(t.Context(), testRepo); err != nil || g.Mode != innerloop.ModeCI {
		t.Errorf("a proposed recipe is not guidance: %+v, %v", g, err)
	}
}

func TestNew_RejectsIncompleteDeps(t *testing.T) {
	t.Parallel()
	r := newRig(t, memStore, innerloop.Config{})
	good := innerloop.Deps{Store: r.st, CI: r.ci, Now: r.clock, Identity: "i", BuildVersion: "v"}
	for name, mut := range map[string]func(*innerloop.Deps){
		"store": func(d *innerloop.Deps) { d.Store = nil }, "ci": func(d *innerloop.Deps) { d.CI = nil },
		"clock": func(d *innerloop.Deps) { d.Now = nil }, "identity": func(d *innerloop.Deps) { d.Identity = "" },
		"version": func(d *innerloop.Deps) { d.BuildVersion = "" },
	} {
		d := good
		mut(&d)
		if _, err := innerloop.New(d, innerloop.Config{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := innerloop.New(good, innerloop.Config{MaxGreenAge: -1}); err == nil {
		t.Error("negative age accepted")
	}
}
