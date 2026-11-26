// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/verify"
)

func TestParseDeclaration_Table(t *testing.T) { // CON-8
	t.Parallel()
	const ok = "intro\n\n## Impact\nwhat changes\n\n## Recovery\nrevert it\n"
	tests := []struct {
		name string
		body string
		ok   bool
	}{
		{"both sections", ok, true},
		{"crlf", strings.ReplaceAll(ok, "\n", "\r\n"), true},
		{"missing recovery", "## Impact\nx\n", false},
		{"missing impact", "## Recovery\nx\n", false},
		{"empty section", "## Impact\n\n## Recovery\nx\n", false},
		{"indented heading", " ## Impact\nx\n\n## Recovery\ny\n", false},
		{"wrong level", "### Impact\nx\n\n## Recovery\ny\n", false},
		{"trailing words", "## Impact now\nx\n\n## Recovery\ny\n", false},
		{"duplicate section", ok + "\n## Impact\nagain\n", false},
		{"invalid utf-8", ok + "\xff", false},
		{"too large", ok + strings.Repeat("a", verify.MaxBodyBytes), false},
		{"section ends at any heading", "## Impact\nx\n# other\n## Recovery\ny\n", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, got := verify.ParseDeclaration(tc.body)
			if got != tc.ok {
				t.Errorf("ParseDeclaration ok = %t, want %t", got, tc.ok)
			}
		})
	}
}

func TestParseDeclaration_RevisionsTrackTheSections(t *testing.T) { // CON-8
	t.Parallel()
	a, _ := verify.ParseDeclaration("## Impact\none\n## Recovery\ntwo\n")
	same, _ := verify.ParseDeclaration("prose\n## Impact\n  one  \n\n## Recovery\ntwo\n\n")
	edited, _ := verify.ParseDeclaration("## Impact\nONE\n## Recovery\ntwo\n")
	if a != same {
		t.Errorf("surrounding space and prose changed the revisions: %+v vs %+v", a, same)
	}
	if a.ImpactRevision == edited.ImpactRevision || a.RecoveryRevision != edited.RecoveryRevision {
		t.Errorf("an edit of the impact must change only its revision: %+v vs %+v", a, edited)
	}
	if !strings.HasPrefix(a.ImpactRevision, "sha256:") || len(a.ImpactRevision) != len("sha256:")+64 {
		t.Errorf("revision %q is not sha256: and 64 hex", a.ImpactRevision)
	}
}
