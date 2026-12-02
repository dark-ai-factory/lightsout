// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"fmt"
	"testing"
)

func TestMetadataBytes_BundleEqualsRecord(t *testing.T) { // INT-6
	t.Parallel()
	b := Bundle{
		Suite: SuiteID{Repo: "github:1", Issue: 7}, IntentRevision: "intent-1",
		Scenarios: []Binding{
			{ScenarioID: "SC-1", Layer: "go", Entry: "case-a", Private: []string{"case-a2", "case-a3"}},
			{ScenarioID: "SC-2", Layer: "cypress", Entry: "case-b"},
		},
		Files: []File{
			{Path: "tests/a_test.go", Mode: 0o644, Kind: KindTest, Bytes: make([]byte, 1000)},
			{Path: "fixtures/d.json", Mode: 0o644, Kind: KindFixture, Bytes: []byte("{}")},
		},
		Correction: &Correction{Replaces: "sha256:r", FailedRun: "run-1", Reason: "why"},
	}
	want := len("github:1") + len(b.Parent) + len("intent-1") +
		len("SC-1") + len("go") + len("case-a") + len("case-a2") + len("case-a3") +
		len("SC-2") + len("cypress") + len("case-b") +
		len("sha256:r") + len("run-1") + len("why") +
		len("tests/a_test.go") + len(KindTest) + 64 + len("fixtures/d.json") + len(KindFixture) + 64
	if got := b.metadataBytes(); got != want {
		t.Errorf("Bundle.metadataBytes = %d, want %d", got, want)
	}
	if got := b.MetadataBytes(); got != want {
		t.Errorf("Bundle.MetadataBytes = %d, want %d", got, want)
	}
	rec := b
	rec.Files = nil
	r := &RevisionRecord{Bundle: rec, Files: fileMetas(b.normalized().Files)}
	if got := r.metadataBytes(); got != want {
		t.Errorf("RevisionRecord.metadataBytes = %d, want %d (file bytes must not count)", got, want)
	}
	b.Files[0].Bytes = make([]byte, 5000)
	if got := b.metadataBytes(); got != want {
		t.Errorf("metadataBytes = %d after growing a file, want %d", got, want)
	}
}

func TestRefusalCode_Limit(t *testing.T) { // INT-6, SEC-1
	t.Parallel()
	if got := refusalCode(fmt.Errorf("propose: %w", ErrLimit)); got != "limit" {
		t.Errorf("refusalCode(ErrLimit) = %q, want limit", got)
	}
}
