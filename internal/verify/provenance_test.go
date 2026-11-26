// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/verify"
)

func TestCheckTrailers_Table(t *testing.T) { // NFR-6
	t.Parallel()
	tests := []struct {
		name    string
		msg     string
		keys    []string
		missing []string
	}{
		{"assisted-by present", "subject\n\nbody\n\nAssisted-by: claude", nil, nil},
		{"case-insensitive key", "subject\n\nassisted-BY: claude", nil, nil},
		{"crlf", "subject\r\n\r\nAssisted-by: claude\r\n", nil, nil},
		{"single paragraph is the subject", "Assisted-by: claude", nil, []string{"Assisted-by"}},
		{"no trailer", "subject\n\nsome body", nil, []string{"Assisted-by"}},
		{"empty value", "subject\n\nAssisted-by:", nil, []string{"Assisted-by"}},
		{"blank value", "subject\n\nAssisted-by:   ", nil, []string{"Assisted-by"}},
		{"trailer in the middle", "subject\n\nAssisted-by: claude\n\nand then prose", nil, []string{"Assisted-by"}},
		{"prose in the block voids it", "subject\n\nAssisted-by: claude\nthis is a sentence", nil, []string{"Assisted-by"}},
		{"continuation line", "subject\n\nAssisted-by:\n claude 5", nil, nil},
		{"contract trailer required", "subject\n\nAssisted-by: claude", []string{"Reviewed-by"}, []string{"Reviewed-by"}},
		{"both present", "subject\n\nAssisted-by: claude\nReviewed-by: a", []string{"reviewed-by"}, nil},
		{"duplicate of the default in the contract", "subject\n\nAssisted-by: claude", []string{"assisted-by"}, nil},
		{"a key with a space is not a trailer", "subject\n\nAssisted by: claude", nil, []string{"Assisted-by"}},
		{"empty message", "", nil, []string{"Assisted-by"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := verify.CheckTrailers([]forge.Commit{{SHA: strings.Repeat("a", 40), Message: tc.msg}}, tc.keys)
			var missing []string
			if len(got) == 1 {
				missing = got[0].Missing
			} else if len(got) > 1 {
				t.Fatalf("misses = %+v", got)
			}
			if diff := cmp.Diff(tc.missing, missing); diff != "" {
				t.Errorf("missing (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCheckTrailers_PerCommit(t *testing.T) { // NFR-6
	t.Parallel()
	commits := []forge.Commit{
		{SHA: "a", Message: "s\n\nAssisted-by: x"},
		{SHA: "b", Message: "s"},
		{SHA: "c", Message: "s\n\nAssisted-by: x"},
	}
	got := verify.CheckTrailers(commits, nil)
	if len(got) != 1 || got[0].SHA != "b" {
		t.Fatalf("misses = %+v, want only commit b", got)
	}
	if got := verify.CheckTrailers(nil, nil); len(got) != 0 {
		t.Errorf("no commits: %+v", got)
	}
}
