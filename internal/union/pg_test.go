// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"strconv"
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

// recoveryEnded reports whether the schedule has a train after the failed one and none running or in recovery.
func recoveryEnded(ctx context.Context, r *rig) bool {
	var ended bool
	_ = r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindTrain, "sched:"+repoHex(r.repo))
		if err != nil {
			return nil //nolint:nilerr // no schedule yet: not ended
		}
		var s struct {
			Seq      int    `json:"seq"`
			Current  string `json:"current"`
			Recovery string `json:"recovery"`
		}
		if json.Unmarshal(row.Payload, &s) == nil {
			ended = s.Seq > 1 && s.Current == "" && s.Recovery == ""
		}
		return nil
	})
	return ended
}

// TestPG_RecoveryRacesObserver races the observers of new passes with the re-reads of a recovery in progress: the
// recovery row, the schedule row and the train rows are compared and put in one transaction, so nothing is lost and no
// recovery step is applied twice (REC-1, PIP-11).
func TestPG_RecoveryRacesObserver(t *testing.T) {
	r := pgRig(t)
	for _, key := range []string{"featA", "featB", "prereq"} {
		r.pass(r.newFeature(key, key), "run-"+key)
	}
	r.ci(failsWhen("featB"))
	r.startTrain()
	var extra []*feature
	for i := range 4 {
		f := r.newFeature("x"+strconv.Itoa(i), "other")
		extra = append(extra, f)
		r.accepted.set(f.issue.Number, acceptance.Qualification{Passed: true, Reason: acceptance.QualQualified, RunID: "run-x" + strconv.Itoa(i), CandidateSHA: f.sha})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i, f := range extra {
		wg.Go(func() {
			errs <- retried(t, func() error {
				return r.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
					return r.svc.FeaturePassed(ctx, tx, acceptance.PassObservation{
						Repo: r.repo, Node: f.issue.NodeID, Number: f.issue.Number, RunID: "run-x" + strconv.Itoa(i), CandidateSHA: f.sha,
					})
				})
			})
		})
	}
	wg.Go(func() {
		for range 200 {
			r.clock.Advance(time.Minute)
			if err := retried(t, func() error {
				fn, err := r.svc.RereadTrain(ctx, r.repo)
				if err != nil || fn == nil {
					return err
				}
				return r.st.Tx(ctx, fn)
			}); err != nil {
				errs <- err
				return
			}
			if recoveryEnded(ctx, r) {
				break
			}
		}
		errs <- nil
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("operation failed: %v", err)
		}
	}
	rec := r.recovery(1)
	if rec.Phase != "recovered" || len(rec.Culprits) != 1 || r.train(r.sched().Seq).State != "qualified" {
		t.Fatalf("recovery = %+v, schedule = %+v", rec, r.sched())
	}
	got := map[string]bool{}
	for _, p := range r.sched().Pending {
		got[p.Node] = true
	}
	for _, f := range extra {
		if !got[f.issue.NodeID] {
			t.Errorf("feature %s is not pending: its pass was lost to the race", f.key)
		}
	}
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
