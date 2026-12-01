// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/union"
)

// A schedule row that is well formed but not this version's is never rebuilt: the re-read fails closed and writes
// nothing, so a newer version's state (the queue, the index, the expand evidence) is not lost (REC-4).
func TestSchedule_UnknownRowFailsClosed(t *testing.T) { // REC-4
	t.Parallel()
	edits := map[string]func(jsonObject){
		"an unknown field": func(m jsonObject) { m.set("surprise", true) },
		"another version":  func(m jsonObject) { m.set("v", 2) },
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := oneFeatureTrain(t)
			r.startTrain()
			r.ci(allSuccess)
			r.finishTrain()
			id := "sched:" + repoHex(r.repo)
			r.tamper(id, edit)
			before := bytes.Clone(r.rowBytes(id))
			var held struct {
				Finished []json.RawMessage `json:"finished"`
			}
			if err := json.Unmarshal(before, &held); err != nil || len(held.Finished) != 1 {
				t.Fatalf("the planted row: %v, %d finished", err, len(held.Finished))
			}
			for range 3 {
				r.clock.Advance(3 * time.Hour)
				if _, err := r.fn(); !errors.Is(err, union.ErrCorrupt) {
					t.Fatalf("RereadTrain = %v, want ErrCorrupt", err)
				}
				if err := r.reread(); !errors.Is(err, union.ErrCorrupt) {
					t.Fatalf("reread = %v, want ErrCorrupt", err)
				}
			}
			r.assertFailsClosed(id, before)
		})
	}
}

// A stop with a well-formed reason this version does not know came from a newer version: the row fails closed and is never
// rebuilt, so its queue is not lost. A reason that is malformed is damage and is rebuilt (REC-4).
func TestSchedule_UnknownStopReasonFailsClosed(t *testing.T) { // REC-4
	t.Parallel()
	plant := func(t *testing.T, reason string) (*rig, string) {
		t.Helper()
		r, _ := oneFeatureTrain(t)
		r.startTrain()
		id := "sched:" + repoHex(r.repo)
		r.tamper(id, func(m jsonObject) {
			m.set("stop", map[string]any{"reason": reason})
			m.set("expand_pending", []any{map[string]any{"change": "c-1", "expand_merge": "m-1", "train": "", "manifest": ""}})
		})
		return r, id
	}
	t.Run("a reason of a newer version", func(t *testing.T) {
		t.Parallel()
		r, id := plant(t, "some-future-reason")
		before := bytes.Clone(r.rowBytes(id))
		var held struct {
			Pending       []json.RawMessage `json:"pending"`
			ExpandPending []json.RawMessage `json:"expand_pending"`
		}
		if err := json.Unmarshal(before, &held); err != nil || len(held.Pending) == 0 || len(held.ExpandPending) == 0 {
			t.Fatalf("the planted row: %v, %d pending, %d expand pending", err, len(held.Pending), len(held.ExpandPending))
		}
		for range 3 {
			r.clock.Advance(3 * time.Hour)
			if _, err := r.fn(); !errors.Is(err, union.ErrCorrupt) {
				t.Fatalf("RereadTrain = %v, want ErrCorrupt", err)
			}
			if err := r.reread(); !errors.Is(err, union.ErrCorrupt) {
				t.Fatalf("reread = %v, want ErrCorrupt", err)
			}
		}
		if !bytes.Equal(r.rowBytes(id), before) {
			t.Error("the schedule row was written over")
		}
		if len(r.audits("line-stop")) != 0 || len(r.pager.lineStopPages()) != 0 {
			t.Error("the line was stopped on a row that was not damaged")
		}
	})
	for name, reason := range map[string]string{"in capitals": "Some-Future-Reason", "over 64 characters": strings.Repeat("a", 65)} {
		t.Run("a malformed reason "+name, func(t *testing.T) {
			t.Parallel()
			r, _ := plant(t, reason)
			r.mustReread()
			if s := r.sched(); s.Stop == nil || s.Stop.Reason != "schedule-damaged" {
				t.Fatalf("schedule = %+v, want a rebuilt row stopped as damaged", s)
			}
		})
	}
}

// assertFailsClosed checks that nothing wrote over the row, stopped the line or answered from it.
func (r *rig) assertFailsClosed(id string, before []byte) {
	r.t.Helper()
	if !bytes.Equal(r.rowBytes(id), before) {
		r.t.Error("the schedule row was written over")
	}
	if len(r.audits("line-stop")) != 0 || len(r.pager.lineStopPages()) != 0 {
		r.t.Error("the line was stopped on a row that was not damaged")
	}
	// The other readers fail closed on it too: no answer is made from a row this version cannot read.
	if _, err := r.svc.ExpandEvidence(r.t.Context(), r.repo, r.expandFor(sha(14))); !errors.Is(err, union.ErrCorrupt) {
		r.t.Errorf("ExpandEvidence = %v, want ErrCorrupt", err)
	}
	if err := r.observe(r.feats["a"], "run-new"); !errors.Is(err, union.ErrCorrupt) {
		r.t.Errorf("the observer = %v, want ErrCorrupt", err)
	}
	if !bytes.Equal(r.rowBytes(id), before) {
		r.t.Error("the schedule row was written over by another writer")
	}
}

// A row of the right version that breaks a shape or a limit is damaged, and is rebuilt (REC-4).
func TestSchedule_OverLimitRowRebuilt(t *testing.T) { // REC-4
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(allSuccess)
	r.finishTrain()
	id := "sched:" + repoHex(r.repo)
	r.tamper(id, func(m jsonObject) { m.set("seq", -4) })
	r.mustReread()
	if s := r.sched(); s.Stop == nil || s.Stop.Reason != "schedule-damaged" {
		t.Fatalf("schedule = %+v", s)
	}
}

// A schedule written before epochs keeps its old key formats on every read path: no randomness is drawn by a reader, so a
// source of randomness that fails never fails one (REC-4).
func TestSchedule_PreEpochReadersDrawNoEpoch(t *testing.T) { // REC-4
	t.Parallel()
	raw, err := os.ReadFile(upgradeFixture)
	if err != nil {
		t.Fatal(err)
	}
	var rows []fixtureRow
	if err = json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	r := newRigWith(t, rigOpts{mut: func(d *union.Deps) { d.Rand = failingReader{} }})
	a := r.newFeature("a", "featA")
	err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		for _, row := range rows {
			if _, perr := tx.Put(ctx, store.Row{Kind: store.KindTrain, ID: row.ID, Repo: string(r.repo), SchemaVersion: 1, Payload: row.Payload}, 0, ""); perr != nil {
				return perr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := r.sched(); s.Epoch != "" {
		t.Fatalf("the fixture has an epoch: %+v", s)
	}
	before := bytes.Clone(r.rowBytes("sched:" + repoHex(r.repo)))
	if _, stopped, lerr := r.svc.LineStop(t.Context(), r.repo); lerr != nil || stopped {
		t.Errorf("LineStop = %v, %v", stopped, lerr)
	}
	if oerr := r.observe(a, "run-new"); oerr != nil {
		t.Errorf("FeaturePassed = %v", oerr)
	}
	if _, aerr := r.svc.ExpandEvidence(t.Context(), r.repo, r.expandFor(sha(14))); aerr != nil {
		t.Errorf("ExpandEvidence = %v", aerr)
	}
	if s := r.sched(); s.Epoch != "" {
		t.Errorf("a reader gave the schedule an epoch: %q", s.Epoch)
	}
	if bytes.Equal(before, r.rowBytes("sched:"+repoHex(r.repo))) {
		t.Error("the observation wrote nothing")
	}
}

// failingReader is a source of randomness that always fails.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }
