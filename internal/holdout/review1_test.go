// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"testing"

	"github.com/elliott-davis/lightsout/internal/holdout"
)

// Canonical encoding adjacency (item 17).
func TestCanonicalEncodingFieldBoundaries(t *testing.T) { // INT-7
	t.Parallel()
	base := bundle
	pairs := map[string][2]func(*holdout.Bundle){
		"layer/entry": {
			func(b *holdout.Bundle) { b.Scenarios[0].Layer, b.Scenarios[0].Entry = "ab", "c" },
			func(b *holdout.Bundle) { b.Scenarios[0].Layer, b.Scenarios[0].Entry = "a", "bc" },
		},
		"scenario id/layer": {
			func(b *holdout.Bundle) { b.Scenarios[0].ScenarioID, b.Scenarios[0].Layer = "ab", "c" },
			func(b *holdout.Bundle) { b.Scenarios[0].ScenarioID, b.Scenarios[0].Layer = "a", "bc" },
		},
		"repo/intent": {
			func(b *holdout.Bundle) { b.Suite.Repo, b.IntentRevision = "ab", "c" },
			func(b *holdout.Bundle) { b.Suite.Repo, b.IntentRevision = "a", "bc" },
		},
	}
	for name, p := range pairs {
		x, y := base(), base()
		p[0](&x)
		p[1](&y)
		if x.Revision() == y.Revision() {
			t.Errorf("%s: boundary ambiguity", name)
		}
	}
	a, c := base(), base()
	a.Correction = &holdout.Correction{Replaces: "r", FailedRun: "f", Reason: "one"}
	c.Correction = &holdout.Correction{Replaces: "r", FailedRun: "f", Reason: "two"}
	if a.Revision() == c.Revision() {
		t.Error("correction reason does not change the revision")
	}
	d := base()
	d.Suite.Repo = "github:9"
	if d.Revision() == base().Revision() {
		t.Error("repo does not change the revision")
	}
}
