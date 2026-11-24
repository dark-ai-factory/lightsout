// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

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

// ActivePolicy is the policy of Active without CODEOWNERS: it never loads or checks them, so a repository whose
// recorded CODEOWNERS no longer matches still answers where Active reports OwnersErr. INT-8.
func TestActivePolicy_ReadsNoCodeowners_INT8(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		m := r.bootstrap()
		r.editRepoRow(func(p map[string]any) {
			p["codeowners"] = map[string]any{"path": "CODEOWNERS", "sha256": strings.Repeat("0", 64)}
		})
		act, err := r.act.Active(t.Context(), r.repo)
		if err != nil || act.OwnersErr == nil {
			t.Fatalf("Active = %+v, %v: want the corrupted CODEOWNERS record reported as OwnersErr", act, err)
		}
		ap, err := r.act.ActivePolicy(t.Context(), r.repo)
		if err != nil {
			t.Fatalf("ActivePolicy: %v", err)
		}
		if ap.Revision != m.MergedCommit || ap.Generation != 1 || ap.Policy == nil {
			t.Fatalf("ActivePolicy = %+v, want generation 1 at %s", ap, m.MergedCommit)
		}
	})
}

func TestActivePolicy_NoActivationIsErrNoActivePolicy_INT8(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		if ap, err := r.act.ActivePolicy(t.Context(), r.repo); !errors.Is(err, activation.ErrNoActivePolicy) || ap != nil {
			t.Fatalf("ActivePolicy = %+v, %v; want ErrNoActivePolicy", ap, err)
		}
	})
}

// FenceGenerationTx is the generation the activation recorded, read in the caller's transaction: 0 with none, and
// nothing written then. INT-12.
func TestFenceGenerationTx_ReadsTheRecordedGeneration_INT12(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		read := func() int {
			t.Helper()
			var g int
			err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
				var gerr error
				g, gerr = r.act.FenceGenerationTx(ctx, tx, r.repo)
				return gerr
			})
			if err != nil {
				t.Fatalf("FenceGenerationTx: %v", err)
			}
			return g
		}
		if g := read(); g != 0 {
			t.Fatalf("generation before any activation = %d, want 0", g)
		}
		if _, ok := r.repoRow(); ok {
			t.Fatal("the fence wrote a repo row where there was none")
		}
		r.bootstrap()
		if g := read(); g != 1 {
			t.Fatalf("generation after the first activation = %d, want 1", g)
		}
	})
}

// A committed fence moved the row's version, so a write made against the version read before it conflicts: an
// activation planned before the fence can not commit over it. INT-12, SEC-10.
func TestFenceGenerationTx_MovesTheRowVersion_INT12(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		old, ok := r.repoRow()
		if !ok {
			t.Fatal("no repo row")
		}
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, ferr := r.act.FenceGenerationTx(ctx, tx, r.repo)
			return ferr
		})
		if err != nil {
			t.Fatalf("FenceGenerationTx: %v", err)
		}
		err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			_, perr := tx.Put(ctx, old, old.Version, old.CurrentRevision)
			return perr
		})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("Put with the version read before the fence = %v, want ErrConflict", err)
		}
	})
}

// putSignal closes entered when its transaction starts a Put, which is after every read the transaction made.
type putSignal struct {
	store.Txn
	entered chan struct{}
	once    sync.Once
}

func (p *putSignal) Put(ctx context.Context, row store.Row, expect store.Version, expectRevision string) (store.Version, error) {
	p.once.Do(func() { close(p.entered) })
	return p.Txn.Put(ctx, row, expect, expectRevision)
}

// A fence and an activation-style compare-and-swap of the repo row can not both commit, whichever comes first.
// PostgreSQL only: READ COMMITTED is where a plain read does not fence. INT-12, SEC-10.
func TestFenceGenerationTx_ExcludesAConcurrentActivation_INT12(t *testing.T) {
	t.Parallel()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL activation tests")
	}
	for _, fenceFirst := range []bool{true, false} {
		name := "cas first"
		if fenceFirst {
			name = "fence first"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, func(t *testing.T, clock func() time.Time) store.Store {
				t.Helper()
				return openPG(t, base, clock)
			})
			r.bootstrap()
			fence := func(ctx context.Context, tx store.Txn) error {
				_, err := r.act.FenceGenerationTx(ctx, tx, r.repo)
				return err
			}
			cas := func(ctx context.Context, tx store.Txn) error { return bumpGeneration(ctx, tx, r.repo) }
			first, second := cas, fence
			if fenceFirst {
				first, second = fence, cas
			}
			errFirst, errSecond := raceTx(t, r.st, first, second)
			committed := 0
			for _, err := range []error{errFirst, errSecond} {
				switch {
				case err == nil:
					committed++
				case !errors.Is(err, store.ErrConflict):
					t.Errorf("a transaction failed with %v, want it to commit or conflict", err)
				}
			}
			if committed != 1 {
				t.Errorf("%d transactions committed (first: %v, second: %v), want exactly one", committed, errFirst, errSecond)
			}
		})
	}
}

// bumpGeneration rewrites the repo row with the generation one higher, with a compare-and-swap, as an activation does.
func bumpGeneration(ctx context.Context, tx store.Txn, repo forge.RepoID) error {
	row, err := tx.Get(ctx, store.KindRepo, string(repo))
	if err != nil {
		return fmt.Errorf("get repo row: %w", err)
	}
	var payload map[string]any
	if err = json.Unmarshal(row.Payload, &payload); err != nil {
		return fmt.Errorf("decode repo row: %w", err)
	}
	g, _ := payload["generation"].(float64)
	payload["generation"] = g + 1
	if row.Payload, err = json.Marshal(payload); err != nil {
		return fmt.Errorf("encode repo row: %w", err)
	}
	_, err = tx.Put(ctx, row, row.Version, row.CurrentRevision)
	return err
}

// raceTx runs first in a transaction that has written and not committed, then runs second in another and waits until
// it has read and started its write (so it read the row before first commits), then lets first commit. It returns
// both outcomes.
func raceTx(t *testing.T, st store.Store, first, second func(context.Context, store.Txn) error) (errFirst, errSecond error) {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			if err := first(ctx, tx); err != nil {
				return err
			}
			close(held)
			<-release // the write is made and not committed
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-firstDone:
		t.Fatalf("the first transaction ended early: %v", err)
	}
	entered := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			return second(ctx, &putSignal{Txn: tx, entered: entered})
		})
	}()
	select {
	case <-entered:
	case err := <-secondDone:
		t.Fatalf("the second transaction ended early: %v", err)
	}
	close(release)
	return <-firstDone, <-secondDone
}
