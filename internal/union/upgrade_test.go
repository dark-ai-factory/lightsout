// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/union"
)

var update = flag.Bool("update", false, "rewrite the golden fixtures of testdata")

// fixtureRow is a stored row of the pre-WI-27 fixture.
type fixtureRow struct {
	ID      string          `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

const upgradeFixture = "testdata/pre_wi27_qualified.json"

// dropWI27 removes the fields WI-27 added to a row's payload: the fixture is the rows as WI-26 left them.
func dropWI27(t *testing.T, payload []byte) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"epoch", "last_eligible", "recovery", "stop", "kind", "ejects", "recovery_started", "ejected"} {
		delete(m, k)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// writeUpgradeFixture runs a train to qualified on the rig and writes the rows it left, as they were before epochs.
func writeUpgradeFixture(t *testing.T) {
	t.Helper()
	r := newRig(t)
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.startTrain()
	r.ci(allSuccess)
	v := r.finishTrain()
	ids := []string{
		"sched:" + repoHex(r.repo), "train:" + repoHex(r.repo) + ":1", "qual:" + repoHex(r.repo) + ":" + strings.TrimPrefix(v.Legs["exact"], "sha256:"),
		"feat:" + repoHex(r.repo) + ":" + nodeHash(a.issue.NodeID),
	}
	for _, m := range v.Manifests {
		ids = append(ids, "manifest:"+repoHex(r.repo)+":"+strings.TrimPrefix(m.ID, "sha256:"))
	}
	slices.Sort(ids)
	var rows []fixtureRow
	for _, id := range ids {
		rows = append(rows, fixtureRow{ID: id, Payload: dropWI27(t, r.rowBytes(id))})
	}
	raw, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(upgradeFixture), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(upgradeFixture, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// loadUpgradeFixture puts the rows of the pre-WI-27 fixture into the rig's store.
func loadUpgradeFixture(t *testing.T, r *rig) {
	t.Helper()
	raw, err := os.ReadFile(upgradeFixture)
	if err != nil {
		t.Fatalf("read the fixture (run with -update to write it): %v", err)
	}
	var rows []fixtureRow
	if err = json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	err = r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		for _, row := range rows {
			if bytes.Contains(row.Payload, []byte(`"epoch"`)) {
				t.Fatalf("row %s of the fixture has an epoch: it is not a pre-WI-27 row", row.ID)
			}
			_, perr := tx.Put(ctx, store.Row{Kind: store.KindTrain, ID: row.ID, Repo: string(r.repo), SchemaVersion: 1, Payload: row.Payload}, 0, "")
			if perr != nil {
				return perr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestUpgrade_PreWI27QualifiedThenFailure loads the rows a WI-26 scheduler left after a qualified train (no epoch, no
// last eligible train, no kinds) and fails a later train on the release defaults: the schedule reads, takes an epoch,
// and the recovery finds its base in the index of finished trains.
func TestUpgrade_PreWI27QualifiedThenFailure(t *testing.T) { // REC-2, REC-4
	t.Parallel()
	if *update {
		writeUpgradeFixture(t)
	}
	r := newRig(t)
	r.newFeature("a", "featA") // the feature the fixture's train carried: the same node and number
	loadUpgradeFixture(t, r)
	if s := r.sched(); s.Epoch != "" || s.LastEligible != nil || len(s.Finished) != 1 || s.Finished[0].Verdict != "qualified" {
		t.Fatalf("the fixture's schedule = %+v", s)
	}
	base := r.train(1)
	if q, qerr := r.svc.Qualified(t.Context(), r.repo, base.Legs["exact"]); qerr != nil || !q {
		t.Fatalf("the old qualified train reads as %v, %v", q, qerr)
	}
	// A new feature, a failing train: release defaults fail definitely.
	b := r.newFeature("b", "featB")
	r.pass(b, "run-b")
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == "unit" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.changes.set(nil, nil)
	r.settled()
	s := r.sched()
	if s.Epoch == "" {
		t.Error("the schedule has no epoch after the upgrade")
	}
	failed := r.train(2)
	if failed.Epoch != s.Epoch || !strings.Contains(r.jobsOf(failed.ID)[0].Key, ":"+s.Epoch+":") {
		t.Errorf("train 2 = epoch %q, job key %s", failed.Epoch, r.jobsOf(failed.ID)[0].Key)
	}
	rec := r.recovery(2)
	if rec.Kind != "unflagged" || rec.ID != "r:"+repoHex(r.repo)+":2" {
		t.Fatalf("recovery = %+v", rec)
	}
	if len(r.changes.calls) != 1 || r.changes.calls[0][0] != base.Candidate.SHA || r.changes.calls[0][1] != failed.Candidate.SHA {
		t.Errorf("the changes asked for = %v, want those since the old qualified train %s", r.changes.calls, base.Candidate.SHA)
	}
	if s.Stop == nil || s.Stop.Reason != "no-suspect-change" || s.Stop.Recovery != rec.ID {
		t.Errorf("stop = %+v", s.Stop)
	}
	if got := strconv.Itoa(len(rec.Probes)); got != "0" {
		t.Errorf("%s probes with nothing to bisect", got)
	}
	// The stop and its page name the base the recovery used, though the schedule never remembered a last eligible train.
	r.tick()
	pages := r.pager.lineStopPages()
	if s.Stop.LastEligible != base.Legs["exact"] || len(pages) != 1 || pages[0].Stop.LastEligibleManifest != base.Legs["exact"] {
		t.Errorf("stop = %+v, pages = %+v, want the base's exact manifest %s", s.Stop, pages, base.Legs["exact"])
	}
}
