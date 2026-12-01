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
	fa := r.newFeature("a", "featA") // the feature the fixture's train carried: the same node and number
	loadUpgradeFixture(t, r)
	if s := r.sched(); s.Epoch != "" || s.LastEligible != nil || len(s.Finished) != 1 || s.Finished[0].Verdict != "qualified" {
		t.Fatalf("the fixture's schedule = %+v", s)
	}
	base := r.train(1)
	if q, qerr := r.svc.Qualified(t.Context(), r.repo, base.Legs["exact"]); qerr != nil || !q {
		t.Fatalf("the old qualified train reads as %v, %v", q, qerr)
	}
	if sq, serr := r.svc.SwitchQualification(t.Context(), r.repo, fa.issue.NodeID); serr != nil || sq.Status != "union-qualified" || sq.ManifestID != base.Legs["exact"] {
		t.Fatalf("the old feature reads as %+v, %v", sq, serr)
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

// TestUpgrade_JobNoteConclusionStillRetries: a train row a scheduler from before WI-26d wrote, whose first attempts
// were recorded as a mismatch with the note "conclusion", decodes, and the retry rule still sends the next attempt.
func TestUpgrade_JobNoteConclusionStillRetries(t *testing.T) { // P6, PIP-2
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	v := r.startTrain()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(r.rowBytes("train:"+repoHex(r.repo)+":1"), &m); err != nil {
		t.Fatal(err)
	}
	var jobs []map[string]any
	if err := json.Unmarshal(m["jobs"], &jobs); err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		j["note"] = "conclusion"
		j["recorded"] = map[string]any{"conclusion": "mismatch", "evidence": "factory-mismatch"}
	}
	var err error
	if m["jobs"], err = json.Marshal(jobs); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r.rawPut("train:"+repoHex(r.repo)+":1", raw)
	r.clock.Advance(time.Minute)
	r.mustReread()
	retried := 0
	for _, j := range r.disp.all() {
		if j.Train == v.ID && j.Attempt == 2 {
			retried++
		}
	}
	if retried == 0 {
		t.Errorf("no second attempt was sent for a job noted %q", "conclusion")
	}
}

// TestUpgrade_RecoveryRowWithoutBystandersCountsAll: a recovery row written before bystanders were recorded decodes, and
// its stop counts every feature of the failed train, as before (P6).
func TestUpgrade_RecoveryRowWithoutBystandersCountsAll(t *testing.T) { // P6
	t.Parallel()
	r, _, b := twoProposalsForA(t)
	r.ci(exactOnlyFails)
	r.startTrain()
	r.until(60, "the replacement runs", func() bool {
		s := r.sched()
		return s.Current != "" && r.train(s.Seq).Kind == "replacement"
	})
	id := "rec:" + repoHex(r.repo) + ":1"
	var m map[string]json.RawMessage
	if err := json.Unmarshal(r.rowBytes(id), &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["bystanders"]; !ok {
		t.Fatal("the recovery row has no bystanders to drop")
	}
	delete(m, "bystanders")
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r.rawPut(id, raw)
	r.ci(func(union.Job) candidate.Conclusion { return candidate.ConclusionFailure })
	r.settled()
	if got := r.stopReason(); got != "replacement-failed" {
		t.Fatalf("stop = %q", got)
	}
	if n, ok := r.pendingOf(b); !ok || n != 1 {
		t.Errorf("B: finished %d, pending %v: a row without bystanders counts every feature", n, ok)
	}
}

// TestUpgrade_LastAbortWithoutAtDecodes: a schedule row from before the abort backoff has a last abort with no time: it
// decodes, and no backoff applies to it (P6).
func TestUpgrade_LastAbortWithoutAtDecodes(t *testing.T) { // P6, PIP-11
	t.Parallel()
	r, a := oneFeatureTrain(t)
	r.anc.denyPair(a.sha, sha(3))
	r.mustReread()
	r.wantState(1, "aborted")
	id := "sched:" + repoHex(r.repo)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(r.rowBytes(id), &m); err != nil {
		t.Fatal(err)
	}
	var la map[string]json.RawMessage
	if err := json.Unmarshal(m["last_abort"], &la); err != nil {
		t.Fatal(err)
	}
	if _, ok := la["at"]; !ok {
		t.Fatal("the last abort has no time to drop")
	}
	delete(la, "at")
	var err error
	if m["last_abort"], err = json.Marshal(la); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r.rawPut(id, raw)
	// New inputs are tried at once, as before: no time to back off from.
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.anc.denyPair(a.sha, sha(4))
	r.clock.Advance(time.Minute)
	r.mustReread()
	if n := r.trainRows(); n != 2 {
		t.Errorf("%d train rows, want a second aborted row with no backoff", n)
	}
}

// dropProbeGates leaves the recovery row as a version from before WI-27ad wrote it: no probe records its gates.
func dropProbeGates(r *rig, seq int) {
	r.t.Helper()
	r.tamper("rec:"+repoHex(r.repo)+":"+strconv.Itoa(seq), func(o jsonObject) {
		probes, _ := o.m["probes"].([]any)
		for _, p := range probes {
			if pm, ok := p.(map[string]any); ok {
				delete(pm, "gates")
			}
		}
	})
}

// assertAnnouncementGivenUp ticks once and checks the owed announcement was dropped and the culprit never answered.
func assertAnnouncementGivenUp(t *testing.T, s *scene) {
	t.Helper()
	s.tick()
	if got := s.audits("ejection-announcement-lost"); len(got) != 1 {
		t.Errorf("ejection-announcement-lost audits = %+v, want one", got)
	}
	if got := s.sched().Owed; len(got) != 0 {
		t.Errorf("owed = %v, want it given up", got)
	}
	cs, _ := s.fg.ListComments(t.Context(), s.repo, s.culprit().Number)
	is, _ := s.fg.GetIssue(t.Context(), s.repo, s.culprit().Number)
	if len(cs) != 0 || slices.Contains(is.Labels, "lightsout:union-ejected") {
		t.Errorf("the culprit was answered: comments %+v, labels %v", cs, is.Labels)
	}
}

// A recovery row written before probes recorded their gates fails closed: a bad search probe with no gates matches no
// confirming run, and a bad confirming probe with none is a damaged row (REC-1, REC-2, P4).
func TestUpgrade_PreWI27adRowsFailClosed(t *testing.T) { // REC-1, REC-2, P4
	t.Parallel()
	t.Run("a bad search probe with no gates", func(t *testing.T) {
		t.Parallel()
		r, a, b, c := threeFeatures(t)
		r.ci(failsWhen("featA"))
		r.startTrain()
		r.until(120, "the search ended on a bad probe", func() bool {
			if !r.hasRecovery(1) {
				return false
			}
			rec := r.recovery(1)
			return rec.Hi-rec.Lo <= 1 && rec.Hi < len(rec.Order) && len(probesOfRole(rec, "")) > 0 && len(probesOfRole(rec, "confirm")) == 0 && r.sched().Current == ""
		})
		dropProbeGates(r, 1)
		r.settled()
		if got := r.stopReason(); got != "failure-not-reproduced" {
			t.Fatalf("stop = %q, want failure-not-reproduced", got)
		}
		rec := r.recovery(1)
		if confirm := rec.Probes[soleProbe(t, rec, "confirm")]; confirm.Verdict != "inconclusive" {
			t.Errorf("confirming probe = %+v", confirm)
		}
		assertNothingEjected(t, r, rec, a, b, c)
	})
	t.Run("a bad confirming probe with no gates", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.until(150, "the confirming probe is bad", func() bool {
			if !s.hasRecovery(2) {
				return false
			}
			rec := s.recovery(2)
			i := probesOfRole(rec, "confirm")
			return len(i) == 1 && rec.Probes[i[0]].Verdict == "bad"
		})
		eligible := s.sched().LastEligible
		dropProbeGates(s.rig, 2)
		s.untilStopped()
		if got := s.stopReason(); got != "recovery-row-damaged" {
			t.Fatalf("stop = %q, want recovery-row-damaged", got)
		}
		assertNothingEjected(t, s.rig, s.recovery(2))
		assertEligibleUnchanged(t, s.rig, eligible)
		if len(s.inv.submitted()) != 0 {
			t.Error("an inverse was submitted")
		}
	})
	// A row written before WI-27ad that is already owed its announcement and whose bad confirming probe has no gates is
	// refused by the strict decode: the announcement is given up and nothing is posted (REC-2, REC-4, P4).
	t.Run("an owed recovered row whose bad confirming probe has no gates", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.withoutC2()
		s.until(150, "the change is ejected with its announcement owed", func() bool {
			return len(s.audits("change-ejected")) == 1 && len(s.sched().Owed) == 1
		})
		dropProbeGates(s.rig, 2)
		assertAnnouncementGivenUp(t, s)
	})
	// An inverse row with no good passing-bound probe is refused by the invariant alone: every probe keeps its gates (REC-2, REC-4, P4).
	t.Run("an owed recovered inverse row with no passing-bound probe", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.mergeBuild()
		s.mergedStatus()
		s.until(150, "the change is ejected with its announcement owed", func() bool {
			return len(s.audits("change-ejected")) == 1 && len(s.sched().Owed) == 1
		})
		if got := s.recovery(2).Method; got != "inverse" {
			t.Fatalf("recovery method = %q, want inverse", got)
		}
		s.tamper("rec:"+repoHex(s.repo)+":2", func(o jsonObject) {
			probes, _ := o.m["probes"].([]any)
			kept := probes[:0]
			for _, p := range probes {
				if pm, ok := p.(map[string]any); ok && pm["role"] == "confirm-lo" {
					continue
				}
				kept = append(kept, p)
			}
			o.m["probes"] = kept
		})
		assertAnnouncementGivenUp(t, s)
	})
}
