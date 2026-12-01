// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidates_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/acceptance/acceptancetest"
	"github.com/elliott-davis/lightsout/internal/acceptance/candidates"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/switches"
)

const (
	switchKey = "dark-mode"
	flagsPath = "src/flagd/flags.flagd.json"
	schemaKey = `"$schema":"https://flagd.dev/schema/v0/flags.json"`
	offBool   = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}`
)

func flagdDoc(flags map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range flags {
			if !yield(k) {
				return
			}
		}
	}) {
		parts = append(parts, `"`+k+`":`+flags[k])
	}
	return `{` + schemaKey + `,"flags":{` + strings.Join(parts, ",") + `}}`
}

// goodFiles serves the switch.
func goodFiles() map[string]string {
	return map[string]string{flagsPath: flagdDoc(map[string]string{switchKey: offBool, "other": offBool})}
}

// world is a fake forge with a repository and helpers to build histories.
type world struct {
	t    *testing.T
	fg   *fake.Forge
	repo forge.RepoID
	init string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	fg := fake.New(func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) })
	repo, err := fg.AddRepo(t.Context(), "app", false)
	if err != nil {
		t.Fatal(err)
	}
	init, err := fg.ResolveRef(t.Context(), repo, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	return &world{t: t, fg: fg, repo: repo, init: init}
}

// commit adds a commit with the given parents whose tree has the files. The message makes the SHA unique.
func (w *world) commit(msg string, files map[string]string, parents ...string) string {
	w.t.Helper()
	var entries []gittree.Entry
	for _, p := range slices.Sorted(func(yield func(string) bool) {
		for p := range files {
			if !yield(p) {
				return
			}
		}
	}) {
		entries = append(entries, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(files[p])})
	}
	sha, err := w.fg.CommitTree(w.t.Context(), w.repo, parents, msg, entries)
	if err != nil {
		w.t.Fatal(err)
	}
	return sha
}

func (w *world) setMain(sha string) {
	w.t.Helper()
	if err := w.fg.SetRef(w.t.Context(), w.repo, "refs/heads/main", sha); err != nil {
		w.t.Fatal(err)
	}
}

// chain commits n good commits on top of parent and returns them oldest first.
func (w *world) chain(prefix string, n int, parent string) []string {
	w.t.Helper()
	var out []string
	for i := range n {
		parent = w.commit(fmt.Sprintf("%s-%d", prefix, i), goodFiles(), parent)
		out = append(out, parent)
	}
	return out
}

func sorted(shas ...string) []string {
	out := slices.Clone(shas)
	slices.Sort(out)
	return out
}

func digestOf(sha string) string { return "sha256:" + strings.Repeat(sha[:1], 64) }

// artifacts claims a digest for each commit in the map.
type artifacts struct {
	mu     sync.Mutex
	claims map[string]string
	err    error
	calls  []string
}

func (a *artifacts) ClaimedArtifact(_ context.Context, _ forge.RepoID, sha string) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, sha)
	d, ok := a.claims[sha]
	return d, ok, a.err
}

func (a *artifacts) claim(shas ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range shas {
		a.claims[s] = digestOf(s)
	}
}

// verifier vouches for every claim except the denied ones, and names another source for the swapped ones.
type verifier struct {
	denied  map[string]bool
	swapped map[string]bool
	err     error
}

func (v verifier) VerifyArtifact(_ context.Context, c candidate.ArtifactClaim) (candidate.Provenance, error) {
	switch {
	case v.err != nil:
		return candidate.Provenance{}, v.err
	case v.denied[c.Source]:
		return candidate.Provenance{}, fmt.Errorf("refused: %w", candidate.ErrUnverifiedArtifact)
	case v.swapped[c.Source]:
		other := c
		other.Source = strings.Repeat("9", 40)
		return candidate.Provenance{ArtifactClaim: other}, nil
	}
	return candidate.Provenance{ArtifactClaim: c}, nil
}

// flaky wraps the fake forge with injectable faults.
type flaky struct {
	*fake.Forge
	repoErr, refErr, treeErr error
	commits                  func(base, head string) ([]forge.Commit, error, bool)
}

func (f *flaky) GetRepo(ctx context.Context, r forge.RepoID) (forge.Repo, error) {
	if f.repoErr != nil {
		return forge.Repo{}, f.repoErr
	}
	return f.Forge.GetRepo(ctx, r)
}

func (f *flaky) ResolveRef(ctx context.Context, r forge.RepoID, ref string) (string, error) {
	if f.refErr != nil {
		return "", f.refErr
	}
	return f.Forge.ResolveRef(ctx, r, ref)
}

func (f *flaky) Tree(ctx context.Context, r forge.RepoID, sha string) (fs.FS, error) {
	if f.treeErr != nil {
		return nil, f.treeErr
	}
	return f.Forge.Tree(ctx, r, sha)
}

func (f *flaky) Commits(ctx context.Context, r forge.RepoID, base, head string) ([]forge.Commit, error) {
	if f.commits != nil {
		if cs, err, handled := f.commits(base, head); handled {
			return cs, err
		}
	}
	return f.Forge.Commits(ctx, r, base, head)
}

type pickerRig struct {
	w    *world
	fl   *flaky
	arts *artifacts
	ver  verifier
	logs *strings.Builder
}

func newPickerRig(t *testing.T) *pickerRig {
	t.Helper()
	w := newWorld(t)
	return &pickerRig{
		w: w, fl: &flaky{Forge: w.fg}, arts: &artifacts{claims: map[string]string{}}, logs: &strings.Builder{},
		ver: verifier{denied: map[string]bool{}, swapped: map[string]bool{}},
	}
}

func (r *pickerRig) picker(maxWalk int) *candidates.Picker {
	r.w.t.Helper()
	p, err := candidates.New(candidates.Deps{
		Forge: r.fl, Artifacts: r.arts, Verifier: r.ver, ForgeName: "fake",
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}, candidates.Config{MaxWalk: maxWalk})
	if err != nil {
		r.w.t.Fatal(err)
	}
	return p
}

func (r *pickerRig) pick(contains ...string) (acceptance.Candidate, error) {
	r.w.t.Helper()
	return r.pickKey(switchKey, contains...)
}

// pickKey is pick for another switch key.
func (r *pickerRig) pickKey(key string, contains ...string) (acceptance.Candidate, error) {
	r.w.t.Helper()
	return r.picker(0).Candidate(r.w.t.Context(), acceptance.CandidateRequest{Repo: r.w.repo, Contains: sorted(contains...), SwitchKey: key})
}

func (r *pickerRig) mustPick(want string, contains ...string) acceptance.Candidate {
	r.w.t.Helper()
	got, err := r.pick(contains...)
	if err != nil {
		r.w.t.Fatalf("Candidate: %v", err)
	}
	if got.SHA != want {
		r.w.t.Fatalf("picked %s, want %s", got.SHA, want)
	}
	return got
}

func (r *pickerRig) mustBeUnavailable(contains ...string) {
	r.w.t.Helper()
	got, err := r.pick(contains...)
	if !errors.Is(err, acceptance.ErrCandidateUnavailable) {
		r.w.t.Fatalf("Candidate = %+v, %v; want ErrCandidateUnavailable", got, err)
	}
}

func TestPicker_EarliestCommitContainingEveryMerge(t *testing.T) { // PIP-3
	t.Parallel()
	build := func(t *testing.T) (r *pickerRig, m1, m2, c3 string) {
		t.Helper()
		r = newPickerRig(t)
		w := r.w
		m1 = w.commit("m1", goodFiles(), w.init)
		c2 := w.commit("c2", goodFiles(), m1)
		m2 = w.commit("m2", goodFiles(), c2)
		c3 = w.commit("c3", goodFiles(), m2)
		c4 := w.commit("c4", goodFiles(), c3)
		w.setMain(c4)
		r.arts.claim(m1, c2, m2, c3, c4)
		return r, m1, m2, c3
	}
	t.Run("the newest merge itself", func(t *testing.T) {
		t.Parallel()
		r, m1, m2, _ := build(t)
		got := r.mustPick(m2, m1, m2)
		if got.ArtifactDigest != digestOf(m2) {
			t.Errorf("artifact digest = %q", got.ArtifactDigest)
		}
	})
	t.Run("one merge only", func(t *testing.T) {
		t.Parallel()
		r, m1, _, _ := build(t)
		r.mustPick(m1, m1)
	})
	t.Run("the next commit when the newest merge has no artifact", func(t *testing.T) {
		t.Parallel()
		r, m1, m2, c3 := build(t)
		delete(r.arts.claims, m2)
		r.mustPick(c3, m1, m2)
	})
	t.Run("the head is picked when it is the merge", func(t *testing.T) {
		t.Parallel()
		r := newPickerRig(t)
		m := r.w.commit("m", goodFiles(), r.w.init)
		r.w.setMain(m)
		r.arts.claim(m)
		r.mustPick(m, m)
	})
}

func TestPicker_WalksPastCommitWithoutVerifiedArtifact(t *testing.T) { // PIP-3, PIP-14
	t.Parallel()
	for name, defect := range map[string]func(r *pickerRig, m string){
		"no claim":                func(r *pickerRig, m string) { delete(r.arts.claims, m) },
		"a forged claim":          func(r *pickerRig, m string) { r.ver.denied[m] = true },
		"provenance for a source": func(r *pickerRig, m string) { r.ver.swapped[m] = true },
		"a malformed digest":      func(r *pickerRig, m string) { r.arts.claims[m] = "not-a-digest" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPickerRig(t)
			m := r.w.commit("m", goodFiles(), r.w.init)
			cs := r.w.chain("c", 3, m)
			r.w.setMain(cs[2])
			r.arts.claim(m)
			r.arts.claim(cs...)
			defect(r, m)
			r.mustPick(cs[0], m)
		})
	}
}

func TestPicker_SwitchThatCannotBeServedOnIsRefused(t *testing.T) { // PIP-3
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"a missing key": {flagsPath: flagdDoc(map[string]string{"other": offBool})},
		"a non-boolean key": {flagsPath: flagdDoc(map[string]string{
			switchKey: `{"state":"ENABLED","variants":{"a":"x","b":"y"},"defaultVariant":"a"}`,
		})},
		"two true variants": {flagsPath: flagdDoc(map[string]string{
			switchKey: `{"state":"ENABLED","variants":{"a":true,"b":true,"c":false},"defaultVariant":"c"}`,
		})},
		"conflicting definitions": {
			flagsPath: flagdDoc(map[string]string{switchKey: offBool}),
			"x/flags.flagd.json": flagdDoc(map[string]string{
				switchKey: `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}`,
			}),
		},
		"a tree with a switches problem": {flagsPath: `{"flags":`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPickerRig(t)
			m := r.w.commit("m", files, r.w.init)
			c := r.w.commit("c", files, m)
			r.w.setMain(c)
			r.arts.claim(m, c)
			r.mustBeUnavailable(m)
		})
	}
}

func TestPicker_ConfigDigestIsTheSwitchOnConfig(t *testing.T) { // PIP-3
	t.Parallel()
	r := newPickerRig(t)
	m := r.w.commit("m", goodFiles(), r.w.init)
	r.w.setMain(m)
	r.arts.claim(m)
	got := r.mustPick(m, m)
	tree, err := r.w.fg.Tree(t.Context(), r.w.repo, m)
	if err != nil {
		t.Fatal(err)
	}
	set, err := switches.Detect(t.Context(), tree, switches.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	flagSet, err := set.Digest()
	if err != nil {
		t.Fatal(err)
	}
	digest := func(variant string) string {
		d, derr := acceptance.SwitchConfig{
			V: acceptance.SwitchConfigVersion, SHA: m, FlagSet: flagSet, Feature: switchKey,
			Overrides: []acceptance.Override{{Key: switchKey, Variant: variant}},
		}.Digest()
		if derr != nil {
			t.Fatal(derr)
		}
		return d
	}
	if got.SwitchConfigDigest != digest("on") {
		t.Errorf("config digest = %s, want the on variant's %s", got.SwitchConfigDigest, digest("on"))
	}
	if got.SwitchConfigDigest == digest("off") {
		t.Error("the on and off configurations have the same digest")
	}
}

func TestPicker_CandidateCarriesCanonicalConfig(t *testing.T) { // PIP-3, NFR-4
	t.Parallel()
	r := newPickerRig(t)
	m := r.w.commit("m", goodFiles(), r.w.init)
	r.w.setMain(m)
	r.arts.claim(m)
	c := r.mustPick(m, m)
	if got := acceptance.SwitchConfigDigest(c.SwitchConfig); got != c.SwitchConfigDigest {
		t.Errorf("digest of the text = %s, candidate carries %s", got, c.SwitchConfigDigest)
	}
	cfg, err := acceptance.ParseSwitchConfig(c.SwitchConfig)
	if err != nil {
		t.Fatalf("the candidate's text does not parse: %v", err)
	}
	if cfg.Feature != switchKey || cfg.SHA != m {
		t.Errorf("config = %+v, want feature %q at %s", cfg, switchKey, m)
	}
}

func TestPicker_SwitchBoundsMatchHoldout(t *testing.T) { // WI-24cj, PIP-3
	t.Parallel()
	pick := func(t *testing.T, key string, files map[string]string) (acceptance.Candidate, error) {
		t.Helper()
		r := newPickerRig(t)
		m := r.w.commit("m", files, r.w.init)
		r.w.setMain(m)
		r.arts.claim(m)
		return r.pickKey(key, m)
	}
	t.Run("a 256 byte key is accepted by the store", func(t *testing.T) {
		t.Parallel()
		key := strings.Repeat("k", 256)
		c, err := pick(t, key, map[string]string{flagsPath: flagdDoc(map[string]string{key: offBool})})
		if err != nil {
			t.Fatal(err)
		}
		// IssueGrant validates the record against the store's own bounds and fails the test if it refuses it.
		ho := acceptancetest.New(t, "r1", 7, holdout.Bundle{
			Scenarios: []holdout.Binding{{ScenarioID: "SC-1", Layer: "go", Entry: "case-a"}},
			Files:     []holdout.File{{Path: "tests/a_test.go", Mode: 0o644, Kind: holdout.KindTest, Bytes: []byte("package t")}},
		})
		ho.Grant(acceptancetest.Pins{
			RunID: "run-1", SwitchKey: key, CandidateSHA: c.SHA, ArtifactDigest: c.ArtifactDigest,
			SwitchConfigDigest: c.SwitchConfigDigest, SwitchConfig: c.SwitchConfig,
		}, 1)
	})
	for name, key := range map[string]string{
		"a 257 byte key": strings.Repeat("k", 257), "a 0x7f key": "dark\x7fmode", "a U+2028 key": "dark\u2028mode",
		"a control key": "dark\nmode", "an empty key": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPickerRig(t)
			m := r.w.commit("m", goodFiles(), r.w.init)
			r.w.setMain(m)
			r.arts.claim(m)
			_, err := r.pickKey(key, m)
			if !errors.Is(err, candidates.ErrBadRequest) {
				t.Errorf("error = %v, want ErrBadRequest", err)
			}
		})
	}
	for name, variant := range map[string]string{
		"a 0x7f variant": `o\u007fn`, "a 257 byte variant": strings.Repeat("v", 257), "a U+2028 variant": `o\u2028n`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			doc := `{"state":"ENABLED","variants":{"` + variant + `":true,"off":false},"defaultVariant":"off"}`
			r := newPickerRig(t)
			files := map[string]string{flagsPath: flagdDoc(map[string]string{switchKey: doc})}
			m := r.w.commit("m", files, r.w.init)
			r.w.setMain(m)
			r.arts.claim(m)
			if _, err := r.pick(m); !errors.Is(err, acceptance.ErrCandidateUnavailable) {
				t.Fatalf("error = %v, want ErrCandidateUnavailable", err)
			}
			if !strings.Contains(r.logs.String(), "switch_not_servable") {
				t.Errorf("no switch_not_servable skip in the log: %q", r.logs.String())
			}
		})
	}
}

func TestPicker_MergeNotOnDefaultBranchIsRefused(t *testing.T) { // PIP-3
	t.Parallel()
	t.Run("a merge that is not reachable from the head", func(t *testing.T) {
		t.Parallel()
		r := newPickerRig(t)
		w := r.w
		side := w.commit("side", goodFiles(), w.init)
		c := w.commit("c", goodFiles(), w.init)
		w.setMain(c)
		r.arts.claim(side, c)
		r.mustBeUnavailable(side)
	})
	t.Run("merges that are not linear", func(t *testing.T) {
		t.Parallel()
		r := newPickerRig(t)
		w := r.w
		a := w.commit("a", goodFiles(), w.init)
		b := w.commit("b", goodFiles(), w.init)
		head := w.commit("head", goodFiles(), a, b)
		w.setMain(head)
		r.arts.claim(a, b, head)
		r.mustBeUnavailable(a, b)
	})
	t.Run("a side-branch commit that contains the merge is never picked", func(t *testing.T) {
		t.Parallel()
		r := newPickerRig(t)
		w := r.w
		m := w.commit("m", goodFiles(), w.init)
		c := w.commit("c", goodFiles(), m)
		side := w.commit("side", goodFiles(), m)
		w.setMain(c)
		r.arts.claim(side) // only the side commit has an artifact
		r.mustBeUnavailable(m)
		// With an artifact on a main commit, that one is picked, never the side commit.
		r.arts.claim(c)
		r.mustPick(c, m)
	})
}

func TestPicker_SecondParentMergeOnlyHeadEligible(t *testing.T) { // PIP-3
	t.Parallel()
	setup := func(t *testing.T) (r *pickerRig, s, h1, h2 string) {
		t.Helper()
		r = newPickerRig(t)
		w := r.w
		a := w.commit("a", goodFiles(), w.init)
		s = w.commit("s", goodFiles(), w.init) // the feature merge, on a side line
		h1 = w.commit("h1", goodFiles(), a, s) // reached the default branch through the second parent
		h2 = w.commit("h2", goodFiles(), h1)
		w.setMain(h2)
		return r, s, h1, h2
	}
	t.Run("the head qualifies", func(t *testing.T) {
		t.Parallel()
		r, s, h1, h2 := setup(t)
		r.arts.claim(s, h1, h2)
		r.mustPick(h2, s)
	})
	t.Run("only intermediate commits qualify", func(t *testing.T) {
		t.Parallel()
		r, s, h1, _ := setup(t)
		r.arts.claim(s, h1)
		r.mustBeUnavailable(s)
		if slices.Contains(r.arts.calls, h1) || slices.Contains(r.arts.calls, s) {
			t.Errorf("an intermediate commit was tried: %v", r.arts.calls)
		}
	})
}

func TestPicker_IncompleteListingFallsBackToHead(t *testing.T) { // PIP-3, P6
	t.Parallel()
	r := newPickerRig(t)
	w := r.w
	s := w.commit("s", goodFiles(), w.init)
	cs := w.chain("c", 3, s)
	head := cs[2]
	w.setMain(head)
	r.arts.claim(cs...) // S is unqualified
	r.fl.commits = func(base, hd string) ([]forge.Commit, error, bool) {
		if base == s && hd == head {
			return nil, fmt.Errorf("listing cut short: %w", forge.ErrIncomplete), true
		}
		return nil, nil, false
	}
	r.mustPick(head, s)
}

func TestPicker_WalkIsBoundedButTriesHead(t *testing.T) { // PIP-3, P6
	t.Parallel()
	r := newPickerRig(t)
	w := r.w
	s := w.commit("s", goodFiles(), w.init)
	cs := w.chain("c", 33, s)
	head := cs[len(cs)-1]
	w.setMain(head)
	r.arts.claim(head) // S and the 33 before the head have no artifact
	r.mustPick(head, s)
	if n := len(r.arts.calls); n > 32 {
		t.Errorf("%d commits tried, want at most 32", n)
	}
	if !slices.Contains(r.arts.calls, s) {
		t.Error("the newest merge was not tried first")
	}
}

func TestPicker_ForgeErrorsAreNotUnavailable(t *testing.T) {
	t.Parallel()
	boom := errors.New("the forge is down")
	for name, setup := range map[string]func(r *pickerRig, m, head string){
		"GetRepo":    func(r *pickerRig, _, _ string) { r.fl.repoErr = boom },
		"ResolveRef": func(r *pickerRig, _, _ string) { r.fl.refErr = boom },
		"Tree":       func(r *pickerRig, _, _ string) { r.fl.treeErr = boom },
		"Commits": func(r *pickerRig, _, _ string) {
			r.fl.commits = func(string, string) ([]forge.Commit, error, bool) { return nil, boom, true }
		},
		"the artifact claim": func(r *pickerRig, _, _ string) { r.arts.err = boom },
		"the verifier":       func(r *pickerRig, _, _ string) { r.ver.err = boom },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPickerRig(t)
			m := r.w.commit("m", goodFiles(), r.w.init)
			head := r.w.commit("c", goodFiles(), m)
			r.w.setMain(head)
			r.arts.claim(m, head)
			setup(r, m, head)
			_, err := r.pick(m)
			if err == nil || errors.Is(err, acceptance.ErrCandidateUnavailable) {
				t.Fatalf("error = %v, want a failure that is not ErrCandidateUnavailable", err)
			}
			if !errors.Is(err, boom) {
				t.Errorf("error = %v, want the cause wrapped", err)
			}
		})
	}
}

func TestPicker_RejectsMalformedRequest(t *testing.T) {
	t.Parallel()
	r := newPickerRig(t)
	good := strings.Repeat("a", 40)
	for name, req := range map[string]acceptance.CandidateRequest{
		"no merges":      {Repo: r.w.repo, SwitchKey: switchKey},
		"no key":         {Repo: r.w.repo, Contains: []string{good}},
		"no repo":        {Contains: []string{good}, SwitchKey: switchKey},
		"a short SHA":    {Repo: r.w.repo, Contains: []string{"abc"}, SwitchKey: switchKey},
		"an upper SHA":   {Repo: r.w.repo, Contains: []string{strings.Repeat("A", 40)}, SwitchKey: switchKey},
		"unsorted":       {Repo: r.w.repo, Contains: []string{strings.Repeat("b", 40), good}, SwitchKey: switchKey},
		"a duplicate":    {Repo: r.w.repo, Contains: []string{good, good}, SwitchKey: switchKey},
		"a ref":          {Repo: r.w.repo, Contains: []string{"refs/heads/main"}, SwitchKey: switchKey},
		"a 41-digit SHA": {Repo: r.w.repo, Contains: []string{strings.Repeat("a", 41)}, SwitchKey: switchKey},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := r.picker(0).Candidate(t.Context(), req)
			if !errors.Is(err, candidates.ErrBadRequest) || errors.Is(err, acceptance.ErrCandidateUnavailable) {
				t.Fatalf("error = %v, want ErrBadRequest", err)
			}
		})
	}
}

func TestNew_RejectsBadDeps(t *testing.T) {
	t.Parallel()
	r := newPickerRig(t)
	good := candidates.Deps{Forge: r.fl, Artifacts: r.arts, Verifier: r.ver, ForgeName: "fake", Logger: slog.New(slog.DiscardHandler)}
	if _, err := candidates.New(good, candidates.Config{}); err != nil {
		t.Fatal(err)
	}
	if _, err := candidates.New(good, candidates.Config{MaxWalk: 1}); err == nil {
		t.Error("MaxWalk 1 accepted")
	}
	if _, err := candidates.New(good, candidates.Config{AncestryCache: -1}); err == nil {
		t.Error("negative AncestryCache accepted")
	}
	for name, mut := range map[string]func(*candidates.Deps){
		"forge": func(d *candidates.Deps) { d.Forge = nil }, "artifacts": func(d *candidates.Deps) { d.Artifacts = nil },
		"verifier": func(d *candidates.Deps) { d.Verifier = nil }, "forge name": func(d *candidates.Deps) { d.ForgeName = "" },
		"logger": func(d *candidates.Deps) { d.Logger = nil },
	} {
		d := good
		mut(&d)
		if _, err := candidates.New(d, candidates.Config{}); err == nil {
			t.Errorf("%s: nil accepted", name)
		}
	}
}

func TestPicker_LogsNoTreeOrClaimText(t *testing.T) {
	t.Parallel()
	r := newPickerRig(t)
	m := r.w.commit("m", map[string]string{flagsPath: flagdDoc(map[string]string{"other": offBool}), "secret.txt": "TREE-CANARY"}, r.w.init)
	r.w.setMain(m)
	r.arts.claim(m)
	r.ver.denied[m] = true
	r.mustBeUnavailable(m)
	if strings.Contains(r.logs.String(), "TREE-CANARY") || strings.Contains(r.logs.String(), digestOf(m)) {
		t.Errorf("the log holds tree or claim content:\n%s", r.logs.String())
	}
}

// ---- Ancestry ----

type commitsFunc func(base, head string) ([]forge.Commit, error)

func (f commitsFunc) Commits(_ context.Context, _ forge.RepoID, base, head string) ([]forge.Commit, error) {
	return f(base, head)
}

func TestAncestry_Contains(t *testing.T) { // PIP-3
	t.Parallel()
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	boom := errors.New("down")
	tests := []struct {
		name     string
		anc, des string
		list     []forge.Commit
		err      error
		want     bool
		wantErr  bool
	}{
		{name: "equal SHAs", anc: a, des: a, err: boom, want: true},
		{name: "ancestor: nothing is left", anc: a, des: b, want: true},
		{name: "descendant: commits are left", anc: b, des: a, list: []forge.Commit{{SHA: b}}, want: false},
		{name: "unrelated histories", anc: a, des: b, err: forge.ErrNotFound, want: false},
		{name: "incomplete", anc: a, des: b, err: fmt.Errorf("compare lists 1 of 2 commits: %w", forge.ErrIncomplete), want: false},
		{name: "incomplete with a list", anc: a, des: b, list: []forge.Commit{}, err: forge.ErrIncomplete, want: false},
		{name: "another error", anc: a, des: b, err: boom, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var gotBase, gotHead string
			anc := candidates.Ancestry{Forge: commitsFunc(func(base, head string) ([]forge.Commit, error) {
				gotBase, gotHead = base, head
				return tt.list, tt.err
			})}
			got, err := anc.Contains(t.Context(), "r", tt.anc, tt.des)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("Contains = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
			if tt.wantErr && !errors.Is(err, boom) {
				t.Errorf("error = %v, want the cause wrapped", err)
			}
			if tt.anc != tt.des && (gotBase != tt.des || gotHead != tt.anc) {
				t.Errorf("Commits(%s, %s), want base the descendant and head the ancestor", gotBase, gotHead)
			}
		})
	}
}

func TestAncestry_CachesOnlyDefinitiveAnswers(t *testing.T) { // PIP-3
	t.Parallel()
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	boom := errors.New("down")
	tests := []struct {
		name      string
		list      []forge.Commit
		err       error
		want      bool
		wantErr   bool
		wantCalls int
	}{
		{name: "complete empty answer", want: true, wantCalls: 1},
		{name: "complete non-empty answer", list: []forge.Commit{{SHA: b}}, want: false, wantCalls: 1},
		{name: "not found", err: forge.ErrNotFound, wantCalls: 2},
		{name: "incomplete", err: forge.ErrIncomplete, wantCalls: 2},
		{name: "transport error", err: boom, wantErr: true, wantCalls: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			anc := candidates.Ancestry{Cache: candidates.NewAncestryCache(16), Forge: commitsFunc(func(_, _ string) ([]forge.Commit, error) {
				calls++
				return tt.list, tt.err
			})}
			for range 2 {
				got, err := anc.Contains(t.Context(), "r", a, b)
				if (err != nil) != tt.wantErr || got != tt.want {
					t.Fatalf("Contains = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
				}
				if tt.wantErr && !errors.Is(err, boom) {
					t.Errorf("error = %v, want the cause wrapped", err)
				}
			}
			if calls != tt.wantCalls {
				t.Errorf("forge calls = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}

func TestAncestry_CacheIgnoresRefNames(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	sha := strings.Repeat("a", 40)
	calls := 0
	anc := candidates.Ancestry{Cache: candidates.NewAncestryCache(16), Forge: commitsFunc(func(_, _ string) ([]forge.Commit, error) {
		calls++
		return nil, nil
	})}
	for range 2 {
		for _, pair := range [][2]string{{"main", sha}, {sha, "refs/heads/main"}} {
			if _, err := anc.Contains(t.Context(), "r", pair[0], pair[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if calls != 4 {
		t.Errorf("forge calls = %d, want 4: a ref name must never be cached", calls)
	}
}

func TestAncestry_ZeroValueCacheIsSafe(t *testing.T) { // PIP-3
	t.Parallel()
	anc, desc := strings.Repeat("a", 40), strings.Repeat("b", 40)
	calls := 0
	a := candidates.Ancestry{Cache: &candidates.AncestryCache{}, Forge: commitsFunc(func(_, _ string) ([]forge.Commit, error) {
		calls++
		return nil, nil
	})}
	for range 2 {
		got, err := a.Contains(t.Context(), "r", anc, desc)
		if err != nil || !got {
			t.Fatalf("Contains = %v, %v; want true", got, err)
		}
	}
	if calls != 2 {
		t.Errorf("forge calls = %d, want 2: a zero-value cache stores nothing", calls)
	}
}

func TestAncestry_CacheKeyedByRepo(t *testing.T) { // SEC-10
	t.Parallel()
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	var repos []forge.RepoID
	anc := candidates.Ancestry{Cache: candidates.NewAncestryCache(16), Forge: repoCommits(func(r forge.RepoID) { repos = append(repos, r) })}
	for _, r := range []forge.RepoID{"one", "two", "one", "two"} {
		if _, err := anc.Contains(t.Context(), r, a, b); err != nil {
			t.Fatal(err)
		}
	}
	if diff := cmp.Diff([]forge.RepoID{"one", "two"}, repos); diff != "" {
		t.Errorf("repos asked (-want +got):\n%s", diff)
	}
}

type repoCommits func(forge.RepoID)

func (f repoCommits) Commits(_ context.Context, repo forge.RepoID, _, _ string) ([]forge.Commit, error) {
	f(repo)
	return nil, nil
}

func TestAncestryCache_BoundedEvictsOldest(t *testing.T) { // PIP-3
	t.Parallel()
	shas := []string{strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)}
	asked := map[string]int{}
	anc := candidates.Ancestry{Cache: candidates.NewAncestryCache(2), Forge: commitsFunc(func(_, head string) ([]forge.Commit, error) {
		asked[head]++
		return nil, nil
	})}
	contains := func(ancestor string) {
		t.Helper()
		if _, err := anc.Contains(t.Context(), "r", ancestor, strings.Repeat("f", 40)); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range shas {
		contains(s)
	}
	// The last two are remembered; the first was evicted, so it is asked again (checked last: it evicts the second).
	for _, s := range []string{shas[1], shas[2], shas[0]} {
		contains(s)
	}
	if asked[shas[1]] != 1 || asked[shas[2]] != 1 || asked[shas[0]] != 2 {
		t.Errorf("asked = %v, want the last two asked once and the first twice", asked)
	}
	if got := candidates.NewAncestryCache(0); got == nil {
		t.Error("NewAncestryCache(0) is nil")
	}
}

func TestAncestryCache_ConcurrentUse(t *testing.T) { // PIP-3
	t.Parallel()
	anc := candidates.Ancestry{Cache: candidates.NewAncestryCache(4), Forge: commitsFunc(func(_, head string) ([]forge.Commit, error) {
		if head[0] == '1' {
			return []forge.Commit{{SHA: head}}, nil
		}
		return nil, nil
	})}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				ancestor := strings.Repeat(string(rune('0'+(g+i)%6)), 40)
				got, err := anc.Contains(t.Context(), "r", ancestor, strings.Repeat("f", 40))
				switch {
				case err != nil:
					errs <- err
					return
				case got != (ancestor[0] != '1'):
					errs <- fmt.Errorf("Contains(%s) = %v", ancestor[:1], got)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestPicker_SecondPickMakesNoAncestryCall(t *testing.T) { // PIP-3, P6
	t.Parallel()
	r := newPickerRig(t)
	w := r.w
	m1 := w.commit("m1", goodFiles(), w.init)
	m2 := w.commit("m2", goodFiles(), m1)
	head := w.commit("head", goodFiles(), m2)
	w.setMain(head)
	r.arts.claim(m2, head)
	type call struct{ Base, Head string }
	var calls []call
	r.fl.commits = func(base, head string) ([]forge.Commit, error, bool) {
		calls = append(calls, call{base, head})
		return nil, nil, false
	}
	p := r.picker(0)
	req := acceptance.CandidateRequest{Repo: w.repo, Contains: sorted(m1, m2), SwitchKey: switchKey}
	first, err := p.Candidate(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) < 2 {
		t.Fatalf("the first pick made %d Commits calls, want its ancestry calls and the listing", len(calls))
	}
	calls = nil
	second, err := p.Candidate(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]call{{Base: m2, Head: head}}, calls); diff != "" {
		t.Errorf("second pick Commits calls (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(first, second); diff != "" {
		t.Errorf("candidates differ (-first +second):\n%s", diff)
	}
}

// ---- SwitchConfig ----

// A fixed tree and SHA give one fixed canonical text and digest. The literals were computed once, outside the test, so
// a change to the format, the domain or the flag set digest fails here instead of following the code.
func TestSwitchConfigAt_DigestIsPinnedV2(t *testing.T) { // PIP-3
	t.Parallel()
	w := newWorld(t)
	m := w.commit("m", goodFiles(), w.init)
	cfg, err := candidates.SwitchConfigAt(t.Context(), w.fg, w.repo, m, switchKey)
	if err != nil {
		t.Fatal(err)
	}
	text, err := cfg.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	const (
		wantText   = `{"v":2,"sha":"c15dd5cc76ab06bc06dc64d7973a9d12e7e0fa68","flag_set":"sha256:f2d0698c6e432b9c3268c877bac1932c55bc08936ac2cda98fe70a3e38a3d4b0","feature":"dark-mode","overrides":[{"key":"dark-mode","variant":"on"}]}`
		wantDigest = "sha256:8405ad29c3e617a99ab50db2f4f36044d9576962bedb6728221c9fa5e3d2b0ea"
	)
	if text != wantText {
		t.Errorf("canonical = %s\nwant      %s", text, wantText)
	}
	if got := acceptance.SwitchConfigDigest(text); got != wantDigest {
		t.Errorf("digest = %s, want %s", got, wantDigest)
	}
	if got := hashDomain("lightsout/acceptance/switch-config/v2\n", text); got != wantDigest {
		t.Errorf("the v2 domain's hash of the text = %s, want %s", got, wantDigest)
	}
}

func TestSwitchConfigAt_PickerAndDriverAgree(t *testing.T) { // PIP-3
	t.Parallel()
	w := newWorld(t)
	m := w.commit("m", goodFiles(), w.init)
	a, err := candidates.SwitchConfigAt(t.Context(), w.fg, w.repo, m, switchKey)
	if err != nil {
		t.Fatal(err)
	}
	b, err := candidates.SwitchConfigAt(t.Context(), w.fg, w.repo, m, switchKey)
	if err != nil {
		t.Fatal(err)
	}
	da, _ := a.Digest()
	db, _ := b.Digest()
	if da == "" || da != db {
		t.Errorf("digests %q and %q", da, db)
	}
	if len(a.Overrides) != 1 || a.Overrides[0] != (acceptance.Override{Key: switchKey, Variant: "on"}) || a.SHA != m || a.Feature != switchKey {
		t.Errorf("config = %+v", a)
	}
	if _, err := candidates.SwitchConfigAt(t.Context(), w.fg, w.repo, m, "missing"); !errors.Is(err, candidates.ErrNotServable) {
		t.Errorf("missing key: %v", err)
	}
	if _, err := candidates.SwitchConfigAt(t.Context(), w.fg, w.repo, strings.Repeat("0", 40), switchKey); err == nil || errors.Is(err, candidates.ErrNotServable) {
		t.Errorf("unknown commit: %v, want a read failure that is not ErrNotServable", err)
	}
}

// tooLargeFiles defines the switch in more files than switches.DefaultLimits allows definitions of one key.
func tooLargeFiles() map[string]string {
	files := map[string]string{}
	for i := range 65 {
		files[fmt.Sprintf("x/%d/flags.flagd.json", i)] = flagdDoc(map[string]string{switchKey: offBool})
	}
	return files
}

func TestSwitchConfigAt_TooLargeTreeIsNotServable(t *testing.T) { // PIP-3
	t.Parallel()
	w := newWorld(t)
	m := w.commit("m", tooLargeFiles(), w.init)
	_, err := candidates.SwitchConfigAt(t.Context(), w.fg, w.repo, m, switchKey)
	if !errors.Is(err, candidates.ErrNotServable) {
		t.Fatalf("error = %v, want ErrNotServable", err)
	}
	if !errors.Is(err, candidates.ErrNotServable) || errors.Is(err, switches.ErrTooLarge) {
		t.Errorf("error %v must not expose the switches error", err)
	}
}

func TestPicker_SkipsTooLargeTreeAndPicksLaterCommit(t *testing.T) { // PIP-3
	t.Parallel()
	r := newPickerRig(t)
	m := r.w.commit("m", tooLargeFiles(), r.w.init)
	c := r.w.commit("c", goodFiles(), m)
	r.w.setMain(c)
	r.arts.claim(m, c)
	r.mustPick(c, m)
	mustHave := "switch_not_servable"
	if !strings.Contains(r.logs.String(), mustHave) {
		t.Errorf("log lacks %s:\n%s", mustHave, r.logs.String())
	}
}
