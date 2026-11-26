// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestResolve_ProvenanceTrailersUnion(t *testing.T) { // NFR-6
	t.Parallel()
	p := mustCompile(t,
		tc{"", writableAll + "provenance:\n  trailers: [Reviewed-by]\n"},
		tc{"svc/a", "provenance:\n  trailers: [Co-Developed-By, reviewed-by]\n"},
		tc{"svc/b", "provenance:\n  trailers: [Tested-by]\n"},
		tc{"svc/c", ""},
	)
	tests := []struct {
		name    string
		paths   []string
		want    []string
		sources []string
	}{
		{"root only", []string{"svc/c/x.go"}, []string{"Assisted-by", "Reviewed-by"}, []string{".factory.yaml"}},
		{
			"case-insensitive duplicate keeps the first spelling",
			[]string{"svc/a/x.go"},
			[]string{"Assisted-by", "Co-Developed-By", "Reviewed-by"},
			[]string{".factory.yaml", "svc/a/.factory.yaml"},
		},
		{
			"two siblings union",
			[]string{"svc/a/x.go", "svc/b/x.go"},
			[]string{"Assisted-by", "Co-Developed-By", "Reviewed-by", "Tested-by"},
			[]string{".factory.yaml", "svc/a/.factory.yaml", "svc/b/.factory.yaml"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eff, err := p.Resolve(tc.paths)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, eff.ProvenanceTrailers); diff != "" {
				t.Errorf("ProvenanceTrailers (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.sources, eff.ProvenanceSources); diff != "" {
				t.Errorf("ProvenanceSources (-want +got):\n%s", diff)
			}
		})
	}
}

func TestResolve_ChildTrailerKeepsAssistedBy(t *testing.T) { // NFR-6, CON-12
	t.Parallel()
	p := mustCompile(t, tc{"", writableAll}, tc{"svc", "provenance:\n  trailers: []\n"})
	eff, err := p.Resolve([]string{"svc/x.go"})
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"Assisted-by"}, eff.ProvenanceTrailers); diff != "" {
		t.Errorf("an empty child list must keep Assisted-by (-want +got):\n%s", diff)
	}
	// A contract that names Assisted-by in another case adds nothing: the default spelling stays.
	p = mustCompile(t, tc{"", writableAll + "provenance:\n  trailers: [assisted-by]\n"})
	eff, err = p.Resolve([]string{"x.go"})
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"Assisted-by"}, eff.ProvenanceTrailers); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

func TestParse_ProvenanceTrailerPattern(t *testing.T) { // NFR-6
	t.Parallel()
	p := newParser(t)
	long := strings.Repeat("a", 65)
	many := "[a1, a2, a3, a4, a5, a6, a7, a8, a9]"
	bad := map[string]string{
		"space":      "[\"Not Ok\"]",
		"colon":      "[\"Key:\"]",
		"leading -":  "[\"-key\"]",
		"newline":    "[\"a\\nb\"]",
		"empty":      "[\"\"]",
		"too long":   "[" + long + "]",
		"duplicates": "[a, a]",
		"too many":   many,
	}
	for name, list := range bad {
		doc := head + "provenance:\n  trailers: " + list + "\n"
		if _, err := p.Parse("", []byte(doc)); err == nil {
			t.Errorf("%s: %s was accepted", name, list)
		}
	}
	if _, err := p.Parse("", []byte(head+"provenance:\n  trailers: [Reviewed-by, X1, a-b-c]\n")); err != nil {
		t.Errorf("valid trailers rejected: %v", err)
	}
	if _, err := p.Parse("", []byte(head+"provenance:\n  unknown: 1\n")); err == nil {
		t.Error("an unknown provenance field was accepted")
	}
}
