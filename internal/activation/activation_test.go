// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/store"
)

type policyPayload struct {
	Generation int    `json:"generation"`
	Change     string `json:"change"`
	Contracts  []struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	} `json:"contracts"`
}

type changePayload struct {
	State   string `json:"state"`
	Plan    string `json:"plan"`
	Pending []struct {
		Comment   string `json:"comment"`
		Area      string `json:"area"`
		Principal string `json:"principal"`
	} `json:"pending"`
	Used        []string `json:"used"`
	MergeIntent *struct {
		Head, Plan, Base string
		Generation       int    `json:"generation"`
		TrustDigest      string `json:"trust_digest"`
		InstallRevision  string `json:"install_revision"`
	} `json:"merge_intent"`
	Evidence *struct {
		CodeownersRevision string   `json:"codeowners_revision"`
		CodeownersPath     string   `json:"codeowners_path"`
		InstallRevision    string   `json:"install_revision"`
		Checked            []string `json:"checked"`
		Registry           []struct {
			Gate       string `json:"gate"`
			Registered bool   `json:"registered"`
		} `json:"registry"`
	} `json:"evidence"`
}

func decode[T any](t *testing.T, row store.Row) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(row.Payload, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Generation 1 to 2: an owner of svc-a approves, Approve takes the evidence, Observe adopts the landed policy. CON-2.
func TestActivation_HappyPathGeneration1To2_CON2(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		first := r.bootstrap()
		row, ok := r.repoRow()
		if !ok || row.CurrentRevision != first.MergedCommit || decode[policyPayload](t, row).Generation != 1 {
			t.Fatalf("after bootstrap: %+v, %v", row, ok)
		}
		before := len(r.grants())

		tree := r.edit(map[string]*string{"svc-a/.factory.yaml": s(contractYAML(withGates(verifyGate("lint", false))))})
		pr, head := r.pr(r.carol, tree)
		plan := r.prepare(pr)
		if plan.Generation() != 1 || plan.TrustedBase() != first.MergedCommit || plan.Head() != head {
			t.Fatalf("plan: generation %d, base %s, head %s", plan.Generation(), plan.TrustedBase(), plan.Head())
		}
		if len(plan.Areas()) != 1 || !slices.Equal(plan.Areas()[0].Paths, []string{"svc-a/.factory.yaml"}) {
			t.Fatalf("areas = %+v", plan.Areas())
		}
		// Before any approval Approve blocks without writing.
		if err := r.approve(pr, head); blockedReason(err) != activation.ReasonIncompleteApprovals {
			t.Fatalf("Approve without approvals = %v", err)
		}
		r.approveArea(pr, r.alice, "svc-a/.factory.yaml")
		if err := r.approve(pr, head); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		if got := len(r.grants()) - before; got != 1 {
			t.Errorf("grants for one area = %d, want 1", got)
		}
		cr, _ := r.changeRow(pr)
		if cp := decode[changePayload](t, cr); cp.State != "approved" || cr.ApprovedRevision != plan.Digest() {
			t.Errorf("change row = %+v, approved revision %q", cp, cr.ApprovedRevision)
		}
		if ts := r.transitions("approved"); len(ts) != 2 || ts[1].TemplateVersion != buildVer || ts[1].Attrs["plan"] != plan.Digest() ||
			ts[1].Attrs["areas"] != "1" || ts[1].Attrs["grants"] != "1" || ts[1].Attrs["evidence"] == "" {
			t.Errorf("approval transition = %+v", ts)
		}

		assertApprovalEvidence(t, r, pr, first.MergedCommit, head)

		m := r.merge(pr, head, tree)
		if err := r.observe(m); err != nil {
			t.Fatalf("Observe: %v", err)
		}
		row, _ = r.repoRow()
		pp := decode[policyPayload](t, row)
		if row.CurrentRevision != m.MergedCommit || pp.Generation != 2 || len(pp.Contracts) != 2 {
			t.Errorf("repo row = %+v, payload %+v", row, pp)
		}
		cr, _ = r.changeRow(pr)
		if cp := decode[changePayload](t, cr); cp.State != "activated" {
			t.Errorf("change state = %q", cp.State)
		}
	})
}

// listDigest is the audit record's digest of a list: SHA-256 over the domain and the count, then each item, every
// string with an 8-byte big-endian length prefix.
func listDigest(domain string, items []string) string {
	h := sha256.New()
	put := func(v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	put(domain)
	put(strconv.Itoa(len(items)))
	for _, it := range items {
		put(it)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// assertApprovalEvidence checks that the audit record and the row of the approval carry what it was decided on.
func assertApprovalEvidence(t *testing.T, r *rig, pr int, base, head string) {
	t.Helper()
	cr, _ := r.changeRow(pr)
	ts := r.transitions("approved")
	attrs := ts[len(ts)-1].Attrs
	cp := decode[changePayload](t, cr)
	if cp.Evidence == nil || cp.MergeIntent == nil {
		t.Fatalf("change row lacks the evidence or the merge intent: %s", cr.Payload)
	}
	if attrs["codeowners_revision"] != base || attrs["codeowners_path"] != "CODEOWNERS" ||
		cp.Evidence.CodeownersRevision != base || cp.Evidence.CodeownersPath != "CODEOWNERS" {
		t.Errorf("trusted CODEOWNERS evidence: attrs %v, row %+v", attrs, cp.Evidence)
	}
	if attrs["install_revision"] != installRev || cp.Evidence.InstallRevision != installRev {
		t.Errorf("install revision evidence: attrs %v, row %+v", attrs, cp.Evidence)
	}
	if !slices.Contains(cp.Evidence.Checked, "svc-a/.factory.yaml") || attrs["checked_count"] != strconv.Itoa(len(cp.Evidence.Checked)) ||
		attrs["checked_digest"] != listDigest("lightsout/contract-activation-checked/v1", cp.Evidence.Checked) {
		t.Errorf("checked-scope evidence: attrs %v, row %+v", attrs, cp.Evidence.Checked)
	}
	var answers []string
	for _, a := range cp.Evidence.Registry {
		if !a.Registered {
			t.Errorf("registry answer %+v: an approved plan relied on an unregistered gate", a)
		}
		answers = append(answers, a.Gate+"=true")
	}
	if len(answers) == 0 || attrs["registry_count"] != strconv.Itoa(len(answers)) ||
		attrs["registry_digest"] != listDigest("lightsout/contract-activation-registry/v1", answers) {
		t.Errorf("registry evidence: attrs %v, row %+v", attrs, cp.Evidence.Registry)
	}
	bl := baseline()
	bl.InstallRevision = installRev
	if mi := cp.MergeIntent; mi.Generation != 1 || mi.InstallRevision != installRev || mi.TrustDigest != contract.TrustDigest(bl, defaults()) ||
		mi.Base != base || mi.Head != head {
		t.Errorf("merge intent = %+v", mi)
	}
}
