// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

// openPG opens a store on a fresh database of the server at base.
func openPG(t *testing.T, clock func() time.Time) store.Store {
	t.Helper()
	base := os.Getenv("LIGHTSOUT_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("LIGHTSOUT_TEST_POSTGRES_URL is not set: skipping the PostgreSQL union tests")
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "lo_u_" + hex.EncodeToString(b[:])
	admin, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatalf("connect to PostgreSQL: %v", err)
	}
	if _, err = admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	if err = pgstore.Migrate(t.Context(), u.String(), ""); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := pgstore.Open(t.Context(), pgstore.Config{
		URL: u.String(), Clock: clock, AllowOwnerRuntime: true, Logger: slog.New(slog.DiscardHandler),
		MaxConns: 8, ReservedConns: 1, HoldoutConns: 1,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func pgRig(t *testing.T) *rig {
	t.Helper()
	return newRigWith(t, rigOpts{store: openPG})
}

// retried runs op the way the loop does: a transaction that conflicts is run again.
func retried(t *testing.T, op func() error) error {
	t.Helper()
	var err error
	for range 200 {
		if err = op(); !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrRetry) {
			return err
		}
	}
	return err
}

func TestPG_ObserversAndRereadRaceOnTheScheduleRow(t *testing.T) { // PIP-11
	r := pgRig(t)
	var feats []*feature
	for _, key := range []string{"featA", "featB", "prereq", "other"} {
		f := r.newFeature(key, key)
		feats = append(feats, f)
		r.accepted.set(f.issue.Number, acceptance.Qualification{Passed: true, Reason: acceptance.QualQualified, RunID: "run-" + key, CandidateSHA: f.sha})
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for _, f := range feats {
		wg.Go(func() {
			errs <- retried(t, func() error {
				return r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
					return r.svc.FeaturePassed(ctx, tx, acceptance.PassObservation{
						Repo: r.repo, Node: f.issue.NodeID, Number: f.issue.Number, RunID: "run-" + f.key, CandidateSHA: f.sha,
					})
				})
			})
		})
	}
	wg.Go(func() {
		errs <- retried(t, func() error {
			fn, err := r.svc.RereadTrain(ctx, r.repo)
			if err != nil || fn == nil {
				return err
			}
			return r.st.Tx(ctx, fn)
		})
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("operation failed: %v", err)
		}
	}
	// Nothing was lost: every feature is pending, whichever order the writes took.
	got := map[string]bool{}
	for _, p := range r.sched().Pending {
		got[p.Node] = true
	}
	for _, f := range feats {
		if !got[f.issue.NodeID] {
			t.Errorf("feature %s is not pending: its pass was lost to the race", f.key)
		}
	}
	// A re-read afterwards is consistent with whatever train the race made.
	r.mustReread()
}

func TestPG_JSONBRoundTripDecodesByteExact(t *testing.T) { // FLG-3
	r := pgRig(t)
	a := r.newFeature("a", "featA")
	b := r.newFeature("b", "featB")
	r.pass(a, "run-a")
	r.pass(b, "run-b")
	v := r.startTrain()
	r.ci(allSuccess)
	done := r.finishTrain()
	if done.State != "qualified" {
		t.Fatalf("state = %s", done.State)
	}
	// Every manifest row went through JSONB, which reorders keys: it still decodes to the bytes that were hashed.
	for _, tm := range v.Manifests {
		m := r.manifest(tm.ID)
		env, err := m.Envelope()
		if err != nil || env.Digest != tm.EnvelopeDigest || m.ID() != tm.ID {
			t.Errorf("manifest %s: digest %s, %v", tm.ID, env.Digest, err)
		}
		if len(m.Canonical()) == 0 {
			t.Error("no canonical bytes")
		}
	}
	// The train row round-trips too: the qualified lookup re-reads and decodes everything.
	if ok, err := r.svc.Qualified(t.Context(), r.repo, v.Legs["exact"]); err != nil || !ok {
		t.Errorf("Qualified = %v, %v", ok, err)
	}
	if q, err := r.svc.SwitchQualification(t.Context(), r.repo, a.issue.NodeID); err != nil || q.ManifestID != v.Legs["exact"] {
		t.Errorf("SwitchQualification = %+v, %v", q, err)
	}
	if feats, err := r.svc.TrainFeatures(t.Context(), r.repo, v.ID); err != nil || len(feats) != 2 {
		t.Errorf("TrainFeatures = %v, %v", feats, err)
	}
}
