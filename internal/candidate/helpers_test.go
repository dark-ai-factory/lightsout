// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

const (
	flagsPath = "src/flagd/flags.flagd.json"
	schemaKey = `"$schema":"https://flagd.dev/schema/v0/flags.json"`
	offBool   = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"}`
	rateFlag  = `{"state":"ENABLED","variants":{"low":1,"high":10},"defaultVariant":"low"}`
	tgtFlag   = `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off","targeting":{"if":[{"==":[{"var":"u"},"x"]},"on","off"]}}`
	digest1   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digest2   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// sha returns a 40-digit lowercase hex string that is distinct for each n.
func sha(n int) string { return strings.Repeat(strconv.FormatInt(int64(n%16), 16), 40) }

// flagdDoc wraps flag bodies, keyed by name, in a flagd document.
func flagdDoc(flags map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(flags)) {
		parts = append(parts, `"`+k+`":`+flags[k])
	}
	return `{` + schemaKey + `,"flags":{` + strings.Join(parts, ",") + `}}`
}

func baseFlags() map[string]string {
	return map[string]string{"featA": offBool, "featB": offBool, "rate": rateFlag, "tgt": tgtFlag}
}

func baseFiles() map[string]string { return map[string]string{flagsPath: flagdDoc(baseFlags())} }

func mkTree(t *testing.T, files map[string]string, extra ...gittree.Entry) fs.FS {
	t.Helper()
	var entries []gittree.Entry
	for _, p := range slices.Sorted(maps.Keys(files)) {
		entries = append(entries, gittree.Entry{Path: p, Mode: gittree.ModeBlob, Data: []byte(files[p])})
	}
	tree, err := gittree.New(append(entries, extra...), gittree.Limits{})
	if err != nil {
		t.Fatalf("build tree: %v", err)
	}
	return tree
}

// fakeTrees serves a tree per commit.
type fakeTrees struct {
	trees map[string]fs.FS
	err   error
}

func (f *fakeTrees) Tree(_ context.Context, _ forge.RepoID, sha string) (fs.FS, error) {
	if f.err != nil {
		return nil, f.err
	}
	tree, ok := f.trees[sha]
	if !ok {
		return nil, errors.New("no such commit")
	}
	return tree, nil
}

// fakeVerifier records its claims. By default it vouches for every claim.
type fakeVerifier struct {
	mu    sync.Mutex
	calls []ArtifactClaim
	fn    func(ArtifactClaim) (Provenance, error)
}

func (f *fakeVerifier) VerifyArtifact(_ context.Context, c ArtifactClaim) (Provenance, error) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(c)
	}
	return Provenance{ArtifactClaim: c, Builder: "ci-builder", Evidence: "attestation-1"}, nil
}

func (f *fakeVerifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func gateRef(check, rev string) contract.GateRef {
	return contract.GateRef{ProducerID: "app-1", WorkflowID: "wf-repo/.github/workflows/ci.yml", WorkflowRevision: rev, CheckID: check}
}

func union(check, rev string, mandatory bool) contract.Obligation {
	return contract.Obligation{Gate: contract.Gate{GateRef: gateRef(check, rev), Mandatory: mandatory}}
}

func effOf(rev, inst string, gates ...contract.Obligation) *contract.Effective {
	return &contract.Effective{Revision: rev, InstallRevision: inst, UnionGates: gates}
}

func baseEff() *contract.Effective {
	return effOf(sha(10), sha(11), union("unit", sha(12), true), union("e2e", sha(13), true), union("lint", sha(14), false))
}

// fixture is a tree reader, a verifier and a base input.
type fixture struct {
	trees *fakeTrees
	ver   *fakeVerifier
	in    Input
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return &fixture{
		trees: &fakeTrees{trees: map[string]fs.FS{sha(1): mkTree(t, baseFiles())}},
		ver:   &fakeVerifier{},
		in: Input{
			Forge: "github", Repo: "R_kgDO1", Source: sha(1), ArtifactDigest: digest1, Policy: baseEff(),
		},
	}
}

func (f *fixture) build(t *testing.T) (Manifest, error) {
	t.Helper()
	return Build(t.Context(), f.trees, f.ver, f.in)
}

func (f *fixture) mustBuild(t *testing.T) Manifest {
	t.Helper()
	m, err := f.build(t)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return m
}

func rejectOf(t *testing.T, err error) *RejectError {
	t.Helper()
	var re *RejectError
	if !errors.As(err, &re) {
		t.Fatalf("err = %v, want *RejectError", err)
	}
	return re
}

func flagByKey(vs []FlagValue, key string) FlagValue {
	for _, v := range vs {
		if v.Key == key {
			return v
		}
	}
	return FlagValue{}
}
