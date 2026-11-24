// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// editRepoRow rewrites the payload of the active policy row.
func (r *rig) editRepoRow(edit func(map[string]any)) {
	r.t.Helper()
	row, ok := r.repoRow()
	if !ok {
		r.t.Fatal("no repo row")
	}
	var payload map[string]any
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		r.t.Fatal(err)
	}
	edit(payload)
	raw, err := json.Marshal(payload)
	if err != nil {
		r.t.Fatal(err)
	}
	row.Payload = raw
	if err = r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return perr
	}); err != nil {
		r.t.Fatal(err)
	}
}

// With no activation there is no active policy: the caller blocks every product change. CON-1, CON-6.
func TestActive_NoActivationIsErrNoActivePolicy_CON1(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		act, err := r.act.Active(t.Context(), r.repo)
		if !errors.Is(err, activation.ErrNoActivePolicy) || act != nil {
			t.Fatalf("Active = %+v, %v; want ErrNoActivePolicy", act, err)
		}
	})
}

// The active policy and its CODEOWNERS are read at the active revision, and nothing else. CON-6, SEC-10.
func TestActive_ReturnsThePolicyAndOwnersAtTheActiveRevision_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		m := r.bootstrap()
		// A later commit on the default branch changes nothing about what is active.
		r.setMain(r.commit(r.mainSHA(), r.edit(map[string]*string{"CODEOWNERS": s("* @mallory\n")})))
		act, err := r.act.Active(t.Context(), r.repo)
		if err != nil {
			t.Fatalf("Active: %v", err)
		}
		if act.Revision != m.MergedCommit || act.Generation != 1 {
			t.Errorf("revision, generation = %s, %d; want %s, 1", act.Revision, act.Generation, m.MergedCommit)
		}
		if act.OwnersErr != nil || act.Owners == nil || act.Policy == nil {
			t.Fatalf("Active = %+v", act)
		}
		if act.Policy.Revision() != act.Revision || act.Owners.Revision() != act.Revision {
			t.Errorf("policy at %s and CODEOWNERS at %s, want both at %s", act.Policy.Revision(), act.Owners.Revision(), act.Revision)
		}
		if owners, _, oerr := act.Owners.Owners(t.Context(), "svc-a/main.go"); oerr != nil || len(owners) != 1 || owners[0].Login != "alice" {
			t.Errorf("owners of svc-a/main.go = %v, %v; want alice from the active CODEOWNERS", owners, oerr)
		}
		pp, err := act.Policy.ForPath("svc-a/main.go")
		if err != nil || !pp.Covered {
			t.Errorf("ForPath = %+v, %v; want covered", pp, err)
		}
	})
}

// A contract set that is not the one the activation recorded is not trusted. CON-2, SEC-10.
func TestActive_TamperedContractSetIsBlocked_SEC10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		r.editRepoRow(func(p map[string]any) {
			contracts, _ := p["contracts"].([]any)
			first, _ := contracts[0].(map[string]any)
			first["sha256"] = strings.Repeat("0", 64)
		})
		act, err := r.act.Active(t.Context(), r.repo)
		if blockedReason(err) != activation.ReasonTrustedInvalid || act != nil {
			t.Fatalf("Active = %+v, %v; want blocked trusted-invalid", act, err)
		}
	})
}

// A CODEOWNERS file that is not the recorded one goes into OwnersErr, and the policy is still returned, so a caller
// can report the failure under its own gate. CON-2, CON-7.
func TestActive_TamperedCodeownersIsReportedNotHidden_CON7(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		r.editRepoRow(func(p map[string]any) {
			co, _ := p["codeowners"].(map[string]any)
			co["sha256"] = strings.Repeat("0", 64)
		})
		act, err := r.act.Active(t.Context(), r.repo)
		if err != nil {
			t.Fatalf("Active: %v", err)
		}
		if blockedReason(act.OwnersErr) != activation.ReasonTrustedInvalid || act.Owners != nil || act.Policy == nil {
			t.Errorf("Active = %+v; want the policy, no owners and a trusted-invalid owners error", act)
		}
	})
}

// A transient forge failure is a plain error that a retry may clear, never a policy outcome.
func TestActive_TransientForgeFailureIsRetryable(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, spy := newSpyRig(t, mk)
		m := r.bootstrap()
		spy.treeErr = func(sha string) error {
			if sha == m.MergedCommit {
				return forge.ErrIncomplete
			}
			return nil
		}
		act, err := r.act.Active(t.Context(), r.repo)
		if err == nil || blockedReason(err) != "" || !errors.Is(err, forge.ErrIncomplete) || act != nil {
			t.Fatalf("Active = %+v, %v; want a plain retryable error", act, err)
		}
	})
}
