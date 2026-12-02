// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdouttest

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func (s scenarios) leakCheckPublicPathsUseRepoRule(t *testing.T) { // INT-7
	t.Parallel()
	e := newEnv(t, s.nb)
	rev := e.active()
	zeroWidth := "x" + string(rune(0x200b)) + "y.go"
	nfd := "é.go"
	if !strings.ContainsRune(nfd, 0x301) || !strings.ContainsRune(zeroWidth, 0x200b) {
		t.Fatal("the test paths lost their code points")
	}
	accepted := []string{shortNameTest, shortNameLong, shortNameGit, "a:b_test.go", "trailing.", nfd, zeroWidth}
	for _, p := range accepted {
		if _, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
			Suite: suite, Revision: rev, Files: []holdout.PublicFile{{Path: p, Bytes: []byte("public")}},
		}); err != nil {
			t.Errorf("files path %q: %v", p, err)
		}
		if _, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
			Suite: suite, Revision: rev, Digests: []holdout.PublicDigest{{Path: p, SHA256: strings.Repeat("0", 64)}},
		}); err != nil {
			t.Errorf("digests path %q: %v", p, err)
		}
	}

	got, err := e.store.Read(e.ctx(), "qe", suite, rev)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
		Suite: suite, Revision: rev, Files: []holdout.PublicFile{{Path: shortNameTest, Bytes: got.Bundle.Files[0].Bytes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []holdout.LeakFinding{{Path: shortNameTest, Kind: holdout.LeakFileCopy}}
	if diff := cmp.Diff(want, rep.Findings); diff != "" {
		t.Errorf("findings (-want +got):\n%s", diff)
	}

	for _, p := range []string{"", "/abs.go", "a/../b.go", "a//b.go", "a\x00b", "a\nb.go", "a\x7fb.go", "a\u0085b.go", "a\u009bb.go", "a\u202eb.go", "a\u2028b.go", "a\u2029b.go", "a\u200eb.go", "a\u200fb.go", "a\u061cb.go", "a\u2066b.go", "\xff.go", strings.Repeat("a", 4097)} {
		if _, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
			Suite: suite, Revision: rev, Files: []holdout.PublicFile{{Path: p}},
		}); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("files path %q: got %v, want ErrInvalid", p, err)
		}
		if _, err := e.store.LeakCheck(e.ctx(), "qe", holdout.LeakRequest{
			Suite: suite, Revision: rev, Digests: []holdout.PublicDigest{{Path: p, SHA256: strings.Repeat("0", 64)}},
		}); !errors.Is(err, holdout.ErrInvalid) {
			t.Errorf("digests path %q: got %v, want ErrInvalid", p, err)
		}
	}
}

func (s scenarios) proposeShortNameRuleIsAnchored(t *testing.T) { // INT-6
	t.Parallel()
	for _, p := range []string{"tests/v~2_test.go", "tests/x~1y.go", "tests/a~b.go"} {
		t.Run("accept "+p, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			b := bundle("", intentV1)
			b.Files[0].Path = p
			if _, err := e.store.Propose(e.ctx(), "qe", b); err != nil {
				t.Fatalf("got %v, want accepted", err)
			}
		})
	}
	for _, p := range []string{shortNameGit, shortNameLong, "tests/AB~12", "tests/A~1.B.C"} {
		t.Run("refuse "+p, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, s.nb)
			b := bundle("", intentV1)
			b.Files[0].Path = p
			if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
}

func (s scenarios) proposeRefusesC1Controls(t *testing.T) { // INT-6, SEC-1
	t.Parallel()
	e := newEnv(t, s.nb)
	b := bundle("", intentV1)
	b.Files[0].Path = "tests/a\u0085b.go"
	if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("got %v, want ErrInvalid", err)
	}
}

func (s scenarios) proposeRefusesLineSeparators(t *testing.T) { // INT-6, SEC-1
	t.Parallel()
	for _, p := range []string{"tests/a\u2028b.go", "tests/a\u2029b.go"} {
		t.Run(fmt.Sprintf("%q", p), func(t *testing.T) {
			e := newEnv(t, s.nb)
			b := bundle("", intentV1)
			b.Files[0].Path = p
			if _, err := e.store.Propose(e.ctx(), "qe", b); !errors.Is(err, holdout.ErrInvalid) {
				t.Errorf("path %q: got %v, want ErrInvalid", p, err)
			}
		})
	}
}
