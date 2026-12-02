// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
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

func TestNewRequiresRevisionLimits(t *testing.T) { // PIP-15
	t.Parallel()
	cfg := capsConfig(holdouttest.LayerCaps())
	cfg.Limits = nil
	if _, err := holdout.New(cfg); err == nil || !strings.Contains(err.Error(), "nil revision limits") {
		t.Fatalf("New without limits = %v, want a nil revision limits error", err)
	}
}

func TestNewRequiresIssueResolver(t *testing.T) { // NFR-4, AGT-6
	t.Parallel()
	cfg := capsConfig(holdouttest.LayerCaps())
	cfg.Issues = nil
	if _, err := holdout.New(cfg); err == nil || !strings.Contains(err.Error(), "nil issue resolver") {
		t.Fatalf("New without an issue resolver = %v, want a nil issue resolver error", err)
	}
}

func TestRevisionLimitConstants(t *testing.T) { // PIP-15
	t.Parallel()
	if (holdout.MaxRevisions-holdout.BaseRevisionLimit)%holdout.RevisionRaiseStep != 0 {
		t.Fatalf("raising %d by %d never lands on %d", holdout.BaseRevisionLimit, holdout.RevisionRaiseStep, holdout.MaxRevisions)
	}
}

func TestSuiteStatus_Stuck(t *testing.T) { // PIP-15, P6
	t.Parallel()
	for name, tc := range map[string]struct {
		st   holdout.SuiteStatus
		want bool
	}{
		"below the limit":   {holdout.SuiteStatus{Status: holdout.StatusFrozen}, false},
		"proposed head":     {holdout.SuiteStatus{AtLimit: true, Status: holdout.StatusProposed}, false},
		"eligible head":     {holdout.SuiteStatus{AtLimit: true, Status: holdout.StatusActive, Eligible: true}, false},
		"rejected, no head": {holdout.SuiteStatus{AtLimit: true, NeedsSuccessor: true}, true},
		"stale head":        {holdout.SuiteStatus{AtLimit: true, Status: holdout.StatusStale, NeedsSuccessor: true}, true},
		"active, ineligible, no successor needed": {holdout.SuiteStatus{AtLimit: true, Status: holdout.StatusActive}, false},
		"frozen, no successor needed":             {holdout.SuiteStatus{AtLimit: true, Status: holdout.StatusFrozen}, false},
		"frozen, needs a successor":               {holdout.SuiteStatus{AtLimit: true, Status: holdout.StatusFrozen, NeedsSuccessor: true}, true},
	} {
		if got := tc.st.Stuck(); got != tc.want {
			t.Errorf("%s: Stuck = %v, want %v", name, got, tc.want)
		}
	}
}
