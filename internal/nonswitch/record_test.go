// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/contract"
)

func TestRecord_DigestStableAndDomainSeparated(t *testing.T) { // PIP-9
	t.Parallel()
	d := newEnv(t).eval()
	r := *d.Record
	want := r.Digest()
	if !strings.HasPrefix(want, "sha256:") || len(want) != len("sha256:")+64 {
		t.Fatalf("Digest = %q", want)
	}
	if r.Digest() != want {
		t.Error("Digest is not stable")
	}
	t.Run("order of unordered lists does not matter", func(t *testing.T) {
		t.Parallel()
		c := r
		c.Gates = []GateResult{{Gate: contract.GateRef{CheckID: "b"}}, {Gate: contract.GateRef{CheckID: "a"}}}
		o := r
		o.Gates = []GateResult{{Gate: contract.GateRef{CheckID: "a"}}, {Gate: contract.GateRef{CheckID: "b"}}}
		if c.Digest() != o.Digest() {
			t.Error("gate order changed the digest")
		}
	})
	t.Run("every field changes it", func(t *testing.T) {
		t.Parallel()
		mods := map[string]func(r *Record){
			"head":        func(r *Record) { r.HeadSHA = candSHA },
			"generation":  func(r *Record) { r.Generation++ },
			"approval":    func(r *Record) { r.ApprovalRevision = "x" },
			"impact":      func(r *Record) { r.ImpactRevision = "x" },
			"detection":   func(r *Record) { r.DetectionRan = !r.DetectionRan },
			"expand":      func(r *Record) { r.Expand = &ExpandRef{Change: "c"} },
			"gate run":    func(r *Record) { r.Gates = []GateResult{{RunID: "9"}} },
			"oracle":      func(r *Record) { r.Oracles = []OracleResult{{ReportSHA256: "9"}} },
			"decl":        func(r *Record) { r.Declaration.Rationale = "other" },
			"coverage":    func(r *Record) { r.Coverage = gapCoverage("p", contract.ObservableReads) },
			"kind":        func(r *Record) { r.Kind = "fix" },
			"disposition": func(r *Record) { r.Disposition = Blocked },
			"isolation":   func(r *Record) { r.Isolation = &IsolationEvidence{Attester: "x"} },
			"gate verdict": func(r *Record) {
				r.Gates = []GateResult{{Gate: r.Gates[0].Gate, Disposition: Blocked, Reason: "failed"}}
			},
			"config": func(r *Record) { r.CandidateConfig = "x" },
		}
		for name, mod := range mods {
			c := r
			mod(&c)
			if c.Digest() == want {
				t.Errorf("%s: digest unchanged", name)
			}
		}
	})
	t.Run("domain separated", func(t *testing.T) {
		t.Parallel()
		hex := strings.TrimPrefix(want, "sha256:")
		if hexSum(canonical(declarationDomain, r.Declaration.json())) == hex {
			t.Error("the record digest equals the declaration digest")
		}
		if r.DeclarationDigest == want {
			t.Error("record digest equals its declaration digest")
		}
	})
}
