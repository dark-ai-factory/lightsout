// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

func TestRevisionDeterminism(t *testing.T) { // INT-7
	t.Parallel()
	a := bundle()
	b := bundle()
	b.Scenarios[0], b.Scenarios[1] = b.Scenarios[1], b.Scenarios[0] // order must not matter
	b.Files[0], b.Files[1] = b.Files[1], b.Files[0]
	if a.Revision() != b.Revision() {
		t.Fatal("same bundle, different revision")
	}
	if !strings.HasPrefix(string(a.Revision()), "sha256:") || len(a.Revision()) != len("sha256:")+64 {
		t.Fatalf("bad revision %q", a.Revision())
	}
	mutations := map[string]func(*holdout.Bundle){
		"intent":      func(b *holdout.Bundle) { b.IntentRevision = "intent-9" },
		"parent":      func(b *holdout.Bundle) { b.Parent = holdout.Revision("sha256:" + strings.Repeat("1", 64)) },
		"file byte":   func(b *holdout.Bundle) { b.Files[0].Bytes[0] ^= 1 },
		"file path":   func(b *holdout.Bundle) { b.Files[0].Path = "tests/c_test.go" },
		"file mode":   func(b *holdout.Bundle) { b.Files[0].Mode = 0o755 },
		"file kind":   func(b *holdout.Bundle) { b.Files[0].Kind = holdout.KindAssertion },
		"layer":       func(b *holdout.Bundle) { b.Scenarios[0].Layer = "other" },
		"entry":       func(b *holdout.Bundle) { b.Scenarios[0].Entry = "case-z" },
		"private":     func(b *holdout.Bundle) { b.Scenarios[0].Private = nil },
		"suite issue": func(b *holdout.Bundle) { b.Suite.Issue++ },
		"correction": func(b *holdout.Bundle) {
			b.Correction = &holdout.Correction{Replaces: "r", FailedRun: "run", Reason: "x"}
		},
	}
	for name, mut := range mutations {
		c := bundle()
		mut(&c)
		if c.Revision() == a.Revision() {
			t.Errorf("%s: change did not change the revision", name)
		}
	}
	// Length prefixing: moving a byte between adjacent fields must change the address.
	x, y := bundle(), bundle()
	x.Files[0].Path, x.Files[0].Bytes = "ab", []byte("c")
	y.Files[0].Path, y.Files[0].Bytes = "a", []byte("bc")
	if x.Revision() == y.Revision() {
		t.Error("field boundary ambiguity")
	}
}

func TestNewRequiresCollaborators(t *testing.T) {
	t.Parallel()
	if _, err := holdout.New(holdout.Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
}
