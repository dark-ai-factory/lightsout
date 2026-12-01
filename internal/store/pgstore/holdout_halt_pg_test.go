// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
)

// hoInstall is the install ID of the halt row the holdout tests fence on.
const hoInstall = "install-1"

// rowHalt reads a tiny halt payload ({"halted":bool}) through the reader it is given, so the test proves the read goes
// through the write's own transaction. HaltedNow is never expected.
type rowHalt struct {
	t  *testing.T
	id string
}

func (h rowHalt) HaltedShared(ctx context.Context, r store.SharedReader) (bool, error) {
	row, err := r.GetForShare(ctx, store.KindHalt, h.id)
	if err != nil {
		return false, fmt.Errorf("read halt row: %w", err)
	}
	var p struct {
		Halted bool `json:"halted"`
	}
	if err = json.Unmarshal(row.Payload, &p); err != nil {
		return false, fmt.Errorf("decode halt row: %w", err)
	}
	return p.Halted, nil
}

func (h rowHalt) HaltedNow(context.Context) (bool, error) {
	h.t.Helper()
	h.t.Fatal("HaltedNow was called: the halt state must be read in the write's own transaction")
	return false, nil
}

// putHaltRaw creates or replaces a halt row with the given payload through a worker-pool transaction.
func (e *hoEnv) putHaltRaw(id, payload string) {
	e.t.Helper()
	err := e.st.Tx(e.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row := store.Row{Kind: store.KindHalt, ID: id, Repo: id, SchemaVersion: 1, Payload: json.RawMessage(payload)}
		old, gerr := tx.GetForUpdate(ctx, store.KindHalt, id)
		if errors.Is(gerr, store.ErrNotFound) {
			_, perr := tx.Put(ctx, row, 0, "")
			return perr
		}
		if gerr != nil {
			return gerr
		}
		_, perr := tx.Put(ctx, row, old.Version, old.CurrentRevision)
		return perr
	})
	if err != nil {
		e.t.Fatalf("put halt row: %v", err)
	}
}

// putHalt sets the installation's halt row (hoInstall) to halted or running.
func (e *hoEnv) putHalt(halted bool) {
	e.t.Helper()
	e.putHaltRaw(hoInstall, fmt.Sprintf(`{"halted":%t}`, halted))
}

// opened grants run-1 for suite 7 and opens its first attempt as the runner.
func (e *hoEnv) opened() holdout.Revision {
	e.t.Helper()
	rev := e.active(7, "a")
	if _, err := e.grant(rev); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.open("run-1"); err != nil {
		e.t.Fatal(err)
	}
	return rev
}

// storedAttempt returns the stored first attempt of run-1 and the status of rev.
func (e *hoEnv) storedAttempt(rev holdout.Revision) (holdout.AttemptState, holdout.Status) {
	e.t.Helper()
	var at holdout.AttemptState
	var status holdout.Status
	err := e.st.Holdouts().View(e.t.Context(), hoSuite(7), func(st *holdout.State, _ holdout.ReadTx) error {
		run := st.Runs["run-1"]
		if run == nil || len(run.Attempts) != 1 || st.Revisions[rev] == nil {
			return fmt.Errorf("stored state: %+v", st.Runs)
		}
		at, status = run.Attempts[0], st.Revisions[rev].Status
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return at, status
}

// assertNothingRecorded checks that the attempt is opened with no outcome and the revision is not frozen, now and
// after a restart.
func (e *hoEnv) assertNothingRecorded(rev holdout.Revision) {
	e.t.Helper()
	for _, when := range []string{"before restart", "after restart"} {
		if when == "after restart" {
			e.restart()
		}
		at, status := e.storedAttempt(rev)
		if !at.Opened || at.Outcome != nil || status == holdout.StatusFrozen {
			e.t.Errorf("%s: attempt = %+v, status = %q; want opened, no outcome, not frozen", when, at, status)
		}
		if got := countEntries(chain(e.t, e.st.Decisions(), e.clock.Now), "holdout.record-outcome", "ok"); got != 0 {
			e.t.Errorf("%s: %d record-outcome success entries, want none", when, got)
		}
	}
}

func (e *hoEnv) recordOutcomeDenials() []string {
	e.t.Helper()
	return e.denialReasons("holdout.record-outcome")
}

// denialReasons returns the reasons of the denied entries for target on the denial chain, in order.
func (e *hoEnv) denialReasons(target string) []string {
	e.t.Helper()
	var out []string
	entries := chain(e.t, e.st.Denials(), e.clock.Now)
	for i := range entries {
		en := &entries[i]
		if en.Target == target && en.Outcome == "denied" && en.Decision != nil {
			out = append(out, en.Decision.Reason)
		}
	}
	return out
}

// openPinned opens the first attempt of run-1 with the pins its grant carries.
func (e *hoEnv) openPinned(rev holdout.Revision) (*holdout.Reader, error) {
	run := hoRun(rev)
	return e.hs.OpenPinned(e.t.Context(), "runner:asg-1", "run-1", 1, holdout.JobPins{
		Repo: hoRepo, Issue: 7, CandidateSHA: run.CandidateSHA, ArtifactDigest: run.ArtifactDigest, SwitchConfigDigest: run.SwitchConfigDigest,
		SwitchKey: run.SwitchKey,
	})
}

// assertNothingOpened checks that the first attempt of run-1 is neither opened nor released nor recorded and that no
// open success entry exists, now and after a restart.
func (e *hoEnv) assertNothingOpened(rev holdout.Revision) {
	e.t.Helper()
	for _, when := range []string{"before restart", "after restart"} {
		if when == "after restart" {
			e.restart()
		}
		at, _ := e.storedAttempt(rev)
		if at.Opened || at.Released != "" || at.Outcome != nil || at.Session != "" {
			e.t.Errorf("%s: attempt = %+v; want unopened, unreleased, no outcome", when, at)
		}
		if got := countEntries(chain(e.t, e.st.Decisions(), e.clock.Now), "holdout.open", "ok"); got != 0 {
			e.t.Errorf("%s: %d open success entries, want none", when, got)
		}
	}
}

// waitUngranted blocks until some lock request of the runtime role is waiting, bounded by the test's own deadline.
func waitUngranted(t *testing.T, c *pgx.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		var n int
		err := c.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid WHERE NOT l.granted AND a.usename = current_user`).Scan(&n)
		if err != nil {
			t.Fatalf("poll pg_locks: %v", err)
		}
		if n > 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("no lock wait appeared")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestHoldoutPG_RecordOutcomeHaltedRecordsNothing(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.opened()
	e.putHalt(true)
	err := e.hs.RecordOutcome(t.Context(), "runner:asg-1", "run-1", 1, holdout.Outcome{Passed: true})
	if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
	}
	e.assertNothingRecorded(rev)
	e.assertReleased(rev, holdout.ReleaseFenced, true, "holdout.released")
}

// assertReleased checks that the first attempt of run-1 is stored released with the cause, a release time, whether it
// is opened, and exactly one audit entry for the release, now and after a restart.
func (e *hoEnv) assertReleased(rev holdout.Revision, cause holdout.ReleaseCause, opened bool, target string) {
	e.t.Helper()
	for _, when := range []string{"before restart", "after restart"} {
		if when == "after restart" {
			e.restart()
		}
		at, _ := e.storedAttempt(rev)
		if at.Released != cause || at.ReleasedAt.IsZero() || at.Opened != opened || at.Outcome != nil {
			e.t.Errorf("%s: attempt = %+v; want released %q with a time, opened=%v, no outcome", when, at, cause, opened)
		}
		n := 0
		entries := chain(e.t, e.st.Decisions(), e.clock.Now)
		for i := range entries {
			if entries[i].Target == target {
				n++
			}
		}
		if n != 1 {
			e.t.Errorf("%s: %d %s entries, want 1", when, n, target)
		}
	}
}

func TestHoldoutPG_ReleaseAttemptPersists(t *testing.T) { // PIP-15, P6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.opened()
	if err := e.hs.ReleaseAttempt(t.Context(), "runner:asg-1", "run-1", 1, holdout.ReleaseUnavailable); err != nil {
		t.Fatalf("ReleaseAttempt = %v", err)
	}
	e.assertReleased(rev, holdout.ReleaseUnavailable, true, "holdout.release-attempt")
}

func TestHoldoutPG_OpenPinnedPinsReleasePersists(t *testing.T) { // PIP-15, P6, SEC-10
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "a")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	run := hoRun(rev)
	pins := holdout.JobPins{
		Repo: hoRepo, Issue: 7, CandidateSHA: strings.Repeat("d", 40), ArtifactDigest: run.ArtifactDigest, SwitchConfigDigest: run.SwitchConfigDigest,
		SwitchKey: run.SwitchKey,
	}
	if _, err := e.hs.OpenPinned(t.Context(), "runner:asg-1", "run-1", 1, pins); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("OpenPinned = %v, want ErrDenied", err)
	}
	e.assertReleased(rev, holdout.ReleasePins, false, "holdout.released")
}

func TestHoldoutPG_HaltWaitsForInFlightRecord(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.opened()
	ctx := t.Context()
	reached, release := make(chan struct{}), make(chan struct{})
	hooked := e.buildWith(e.st, e.st.Holdouts().WithBeforeChainAppend(func(ctx context.Context) {
		close(reached)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}), rowHalt{t: t, id: hoInstall})
	recDone := make(chan error, 1)
	go func() {
		recDone <- hooked.RecordOutcome(ctx, "runner:asg-1", "run-1", 1, holdout.Outcome{Passed: true})
	}()
	<-reached // the record holds the halt row's share lock
	haltDone := make(chan error, 1)
	go func() {
		haltDone <- e.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			old, err := tx.GetForUpdate(ctx, store.KindHalt, hoInstall)
			if err != nil {
				return err
			}
			old.Payload = json.RawMessage(`{"halted":true}`)
			_, err = tx.Put(ctx, old, old.Version, old.CurrentRevision)
			return err
		})
	}()
	waitUngranted(t, admin(t, e.runURL)) // the halt transition is waiting on the record
	close(release)
	if err := <-recDone; err != nil {
		t.Fatalf("RecordOutcome = %v, want nil: the halt must wait for it", err)
	}
	if err := <-haltDone; err != nil {
		t.Fatalf("halt transition: %v", err)
	}
	at, _ := e.storedAttempt(rev)
	if at.Outcome == nil || !at.Outcome.Passed {
		t.Errorf("stored outcome = %+v, want the committed pass", at.Outcome)
	}
}

func TestHoldoutPG_RecordBehindHaltIsRefused(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.opened()
	ctx := t.Context()
	locked, proceed := make(chan struct{}), make(chan struct{})
	haltDone := make(chan error, 1)
	go func() {
		haltDone <- e.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			old, err := tx.GetForUpdate(ctx, store.KindHalt, hoInstall)
			if err != nil {
				return err
			}
			close(locked)
			<-proceed
			old.Payload = json.RawMessage(`{"halted":true}`)
			_, err = tx.Put(ctx, old, old.Version, old.CurrentRevision)
			return err
		})
	}()
	<-locked
	recDone := make(chan error, 1)
	go func() {
		recDone <- e.hs.RecordOutcome(ctx, "runner:asg-1", "run-1", 1, holdout.Outcome{Passed: true})
	}()
	waitUngranted(t, admin(t, e.runURL)) // the record's FOR SHARE is queued behind the halt
	close(proceed)
	if err := <-haltDone; err != nil {
		t.Fatalf("halt transition: %v", err)
	}
	err := <-recDone
	if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
	}
	if got := e.recordOutcomeDenials(); !slices.Equal(got, []string{"halted"}) {
		t.Errorf("denial reasons = %v, want [halted]", got)
	}
	e.assertNothingRecorded(rev)
	if got := e.recordOutcomeDenials(); !slices.Equal(got, []string{"halted"}) {
		t.Errorf("denial reasons after restart = %v, want [halted]", got)
	}
}

func TestHoldoutPG_RecordOutcomeHaltRowUnreadableFailsClosed(t *testing.T) { // SEC-6
	baseURL(t)
	for _, tc := range []struct {
		name string
		id   string
		seed func(e *hoEnv, id string)
	}{
		{"missing row", "install-missing", func(*hoEnv, string) {}},
		{"corrupt row", "install-corrupt", func(e *hoEnv, id string) { e.putHaltRaw(id, `{"v":99,"bogus":true}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHoEnv(t, nil)
			rev := e.opened()
			tc.seed(e, tc.id)
			gated := e.buildWith(e.st, e.st.Holdouts(), halt.NewGate(e.st, tc.id))
			err := gated.RecordOutcome(t.Context(), "runner:asg-1", "run-1", 1, holdout.Outcome{Passed: true})
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
			}
			if got := e.recordOutcomeDenials(); !slices.Equal(got, []string{"halt-unknown"}) {
				t.Errorf("denial reasons = %v, want [halt-unknown]", got)
			}
			e.assertNothingRecorded(rev)
		})
	}
}

func TestHoldoutPG_RecordOutcomeHaltRowLockedFailsClosed(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
	rev := e.opened()
	gated := e.buildWith(e.st, e.st.Holdouts(), rowHalt{t: t, id: hoInstall})
	var err error
	// A halt transition holds the halt row FOR UPDATE while the record's FOR SHARE read times out (55P03).
	txErr := e.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		if _, gerr := tx.GetForUpdate(ctx, store.KindHalt, hoInstall); gerr != nil {
			return gerr
		}
		err = gated.RecordOutcome(ctx, "runner:asg-1", "run-1", 1, holdout.Outcome{Passed: true})
		return nil
	})
	if txErr != nil {
		t.Fatalf("holding the halt row: %v", txErr)
	}
	if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("RecordOutcome = %v, want ErrHalted", err)
	}
	if got := e.recordOutcomeDenials(); !slices.Equal(got, []string{"halt-unknown"}) {
		t.Errorf("denial reasons = %v, want [halt-unknown]", got)
	}
	e.assertNothingRecorded(rev)
}

func TestHoldoutPG_RowsReadsHaltRowOnly(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, nil)
	ctx := t.Context()
	err := e.st.Holdouts().Update(ctx, hoSuite(3), func(_ *holdout.State, tx holdout.WriteTx) error {
		rt, ok := tx.(holdout.RowsTx)
		if !ok {
			return errors.New("the write transaction is not a RowsTx")
		}
		if _, gerr := rt.Rows().GetForShare(ctx, store.KindIssue, "x"); gerr == nil {
			t.Error("GetForShare of a non-halt kind succeeded")
		}
		if _, gerr := rt.Rows().GetForShare(ctx, store.KindHalt, "install-absent"); !errors.Is(gerr, store.ErrNotFound) {
			t.Errorf("GetForShare of a missing halt row = %v, want ErrNotFound", gerr)
		}
		row, gerr := rt.Rows().GetForShare(ctx, store.KindHalt, hoInstall)
		if gerr != nil || row.ID != hoInstall {
			t.Errorf("GetForShare of the halt row = %+v, %v", row, gerr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Update after refused reads: %v (the refusals must not be sticky)", err)
	}
	err = e.st.Holdouts().View(ctx, hoSuite(3), func(_ *holdout.State, tx holdout.ReadTx) error {
		if _, ok := tx.(holdout.RowsTx); ok {
			t.Error("View's ReadTx is a RowsTx: FOR SHARE is not allowed in its read-only transaction")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHoldoutPG_OpenHaltedOpensNothing(t *testing.T) { // SEC-6
	baseURL(t)
	for _, name := range []string{"Open", "OpenPinned"} {
		t.Run(name, func(t *testing.T) {
			e := newHoEnv(t, nil)
			rev := e.active(7, "a")
			if _, err := e.grant(rev); err != nil {
				t.Fatal(err)
			}
			call := func() (*holdout.Reader, error) {
				if name == "Open" {
					return e.open("run-1")
				}
				return e.openPinned(rev)
			}
			e.putHalt(true)
			rd, err := call()
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("%s = %v, want ErrHalted", name, err)
			}
			if rd != nil {
				t.Error("a reader came back with the refusal")
			}
			e.assertNothingOpened(rev)
			if got := e.denialReasons("holdout.open"); !slices.Equal(got, []string{"halted"}) {
				t.Errorf("denial reasons = %v, want [halted]", got)
			}
			e.putHalt(false)
			if rd, err = call(); err != nil || rd == nil {
				t.Fatalf("%s after the resume = %v, %v", name, rd, err)
			}
			if at, _ := e.storedAttempt(rev); !at.Opened {
				t.Errorf("attempt = %+v, want opened after the resume", at)
			}
		})
	}
}

func TestHoldoutPG_HaltWaitsForInFlightOpen(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "a")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	reached, release := make(chan struct{}), make(chan struct{})
	hooked := e.buildWith(e.st, e.st.Holdouts().WithBeforeChainAppend(func(ctx context.Context) {
		close(reached)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}), rowHalt{t: t, id: hoInstall})
	openDone := make(chan error, 1)
	go func() {
		_, err := hooked.Open(ctx, "runner:asg-1", "run-1", 1)
		openDone <- err
	}()
	<-reached // the open holds the halt row's share lock
	haltDone := make(chan error, 1)
	go func() {
		haltDone <- e.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			old, err := tx.GetForUpdate(ctx, store.KindHalt, hoInstall)
			if err != nil {
				return err
			}
			old.Payload = json.RawMessage(`{"halted":true}`)
			_, err = tx.Put(ctx, old, old.Version, old.CurrentRevision)
			return err
		})
	}()
	waitUngranted(t, admin(t, e.runURL)) // the halt transition is waiting on the open
	close(release)
	if err := <-openDone; err != nil {
		t.Fatalf("Open = %v, want nil: the halt must wait for it", err)
	}
	if err := <-haltDone; err != nil {
		t.Fatalf("halt transition: %v", err)
	}
	if at, _ := e.storedAttempt(rev); !at.Opened {
		t.Errorf("stored attempt = %+v, want opened", at)
	}
}

func TestHoldoutPG_OpenBehindHaltIsRefused(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, nil)
	rev := e.active(7, "a")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	locked, proceed := make(chan struct{}), make(chan struct{})
	haltDone := make(chan error, 1)
	go func() {
		haltDone <- e.st.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			old, err := tx.GetForUpdate(ctx, store.KindHalt, hoInstall)
			if err != nil {
				return err
			}
			close(locked)
			<-proceed
			old.Payload = json.RawMessage(`{"halted":true}`)
			_, err = tx.Put(ctx, old, old.Version, old.CurrentRevision)
			return err
		})
	}()
	<-locked
	openDone := make(chan error, 1)
	go func() {
		_, err := e.hs.Open(ctx, "runner:asg-1", "run-1", 1)
		openDone <- err
	}()
	waitUngranted(t, admin(t, e.runURL)) // the open's FOR SHARE is queued behind the halt
	close(proceed)
	if err := <-haltDone; err != nil {
		t.Fatalf("halt transition: %v", err)
	}
	err := <-openDone
	if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("Open = %v, want ErrHalted", err)
	}
	if got := e.denialReasons("holdout.open"); !slices.Equal(got, []string{"halted"}) {
		t.Errorf("denial reasons = %v, want [halted]", got)
	}
	e.assertNothingOpened(rev)
	if got := e.denialReasons("holdout.open"); !slices.Equal(got, []string{"halted"}) {
		t.Errorf("denial reasons after restart = %v, want [halted]", got)
	}
}

func TestHoldoutPG_OpenHaltRowUnreadableFailsClosed(t *testing.T) { // SEC-6
	baseURL(t)
	for _, tc := range []struct {
		name string
		id   string
		seed func(e *hoEnv, id string)
	}{
		{"missing row", "install-missing", func(*hoEnv, string) {}},
		{"corrupt row", "install-corrupt", func(e *hoEnv, id string) { e.putHaltRaw(id, `{"v":99,"bogus":true}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHoEnv(t, nil)
			rev := e.active(7, "a")
			if _, err := e.grant(rev); err != nil {
				t.Fatal(err)
			}
			tc.seed(e, tc.id)
			gated := e.buildWith(e.st, e.st.Holdouts(), halt.NewGate(e.st, tc.id))
			rd, err := gated.Open(t.Context(), "runner:asg-1", "run-1", 1)
			if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("Open = %v, want ErrHalted", err)
			}
			if rd != nil {
				t.Error("a reader came back with the refusal")
			}
			if got := e.denialReasons("holdout.open"); !slices.Equal(got, []string{"halt-unknown"}) {
				t.Errorf("denial reasons = %v, want [halt-unknown]", got)
			}
			e.assertNothingOpened(rev)
		})
	}
}

func TestHoldoutPG_OpenHaltRowLockedFailsClosed(t *testing.T) { // SEC-6
	baseURL(t)
	e := newHoEnv(t, func(c *pgstore.Config) { c.LockTimeout = 300 * time.Millisecond })
	rev := e.active(7, "a")
	if _, err := e.grant(rev); err != nil {
		t.Fatal(err)
	}
	gated := e.buildWith(e.st, e.st.Holdouts(), rowHalt{t: t, id: hoInstall})
	var err error
	// A halt transition holds the halt row FOR UPDATE while the open's FOR SHARE read times out (55P03).
	txErr := e.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		if _, gerr := tx.GetForUpdate(ctx, store.KindHalt, hoInstall); gerr != nil {
			return gerr
		}
		_, err = gated.Open(ctx, "runner:asg-1", "run-1", 1)
		return nil
	})
	if txErr != nil {
		t.Fatalf("holding the halt row: %v", txErr)
	}
	if !errors.Is(err, holdout.ErrHalted) || errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("Open = %v, want ErrHalted", err)
	}
	if got := e.denialReasons("holdout.open"); !slices.Equal(got, []string{"halt-unknown"}) {
		t.Errorf("denial reasons = %v, want [halt-unknown]", got)
	}
	e.assertNothingOpened(rev)
}
