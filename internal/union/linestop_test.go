// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"

	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/union"
)

func TestNew_RequiresPager(t *testing.T) { // REC-4
	t.Parallel()
	r := newRig(t)
	d := r.deps()
	d.Pager = nil
	if _, err := union.New(d, r.cfg); err == nil {
		t.Fatal("New accepted a nil pager: a line stop pages the owner")
	}
}

func TestNew_RefusesBadRecoveryConfig(t *testing.T) { // REC-3, REC-4
	t.Parallel()
	r := newRig(t)
	tests := map[string]func(*union.Config){
		"no inverse retries":       func(c *union.Config) { c.InverseRetries = 0 },
		"negative inverse retries": func(c *union.Config) { c.InverseRetries = -1 },
		"too many probes":          func(c *union.Config) { c.MaxProbes = union.MaxProbesLimit + 1 },
		"negative probes":          func(c *union.Config) { c.MaxProbes = -1 },
		"negative inverse timeout": func(c *union.Config) { c.InverseTimeout = -time.Hour },
		"negative artifact timeout": func(c *union.Config) {
			c.ArtifactTimeout = -time.Hour
		},
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := r.cfg
			mut(&cfg)
			if _, err := union.New(r.deps(), cfg); err == nil {
				t.Fatal("New accepted it")
			}
		})
	}
	// The defaults are the documented ones, and the limits themselves are fine.
	cfg := r.cfg
	cfg.MaxProbes = union.MaxProbesLimit
	if _, err := union.New(r.deps(), cfg); err != nil {
		t.Errorf("the most probes was refused: %v", err)
	}
}

// stoppedScene is a scene whose recovery ended in a stop on the inverse timeout, with the owner not told yet.
func stoppedScene(t *testing.T) *scene {
	t.Helper()
	s := newScene(t, nil)
	s.until(100, "an inverse is asked for", func() bool { return len(s.inv.submitted()) == 1 })
	s.clock.Advance(25 * time.Hour)
	s.mustReread()
	if got := s.stopReason(); got != "inverse-timeout" {
		t.Fatalf("stop = %q", got)
	}
	return s
}

func TestLineStop_PagesOwnerWithAttemptsChecksAndLastEligible(t *testing.T) { // REC-4
	t.Parallel()
	s := stoppedScene(t)
	if len(s.pager.lineStopPages()) != 0 {
		t.Fatal("the owner was paged by the re-read that set the stop")
	}
	s.tick()
	pages := s.pager.lineStopPages()
	if len(pages) != 1 || pages[0].Stop == nil {
		t.Fatalf("pages = %+v", pages)
	}
	st := pages[0].Stop
	rec := s.recovery(2)
	base := s.train(1)
	if st.Train != rec.Failed || st.Reason != "inverse-timeout" || st.LastEligibleManifest != base.Legs["exact"] || !slices.Equal(st.FailingChecks, []string{"unit"}) {
		t.Errorf("stop detail = %+v", st)
	}
	var kinds []string
	for _, a := range st.Attempts {
		kinds = append(kinds, a.Kind)
	}
	if !slices.Equal(kinds, []string{"probe", "probe", "confirming-probe", "inverse"}) {
		t.Fatalf("attempts = %+v", st.Attempts)
	}
	if a := st.Attempts[0]; a.Train != rec.Probes[0].Train || a.Manifest != rec.Probes[0].Manifest || a.Verdict != "good" || a.Change != s.changes[0].Number {
		t.Errorf("the first attempt = %+v", a)
	}
	if a := st.Attempts[3]; a.Change != s.culprit().Number || a.Verdict != "pending" {
		t.Errorf("the inverse attempt = %+v", a)
	}
	wantKey := "union-page:line-stop:" + s.sched().Epoch + ":" + rec.ID
	if pages[0].Key != wantKey || pages[0].Repo != s.repo {
		t.Errorf("page = %+v, want key %s", pages[0], wantKey)
	}
	// The failed train's issue got the receipt.
	cs := s.comments(s.e)
	last := cs[len(cs)-1].Body
	if !strings.HasPrefix(last, s.train(2).marker("line-stop")+"\n") || !strings.Contains(last, "inverse-timeout") || !strings.Contains(last, base.Legs["exact"]) {
		t.Errorf("the last receipt:\n%s", last)
	}
	if got := s.audits("line-stop-paged"); len(got) != 1 {
		t.Errorf("line-stop-paged audits = %d", len(got))
	}
	if st := s.sched().Stop; st == nil || !st.Paged {
		t.Errorf("stop = %+v", st)
	}
	view, ok, err := s.svc.LineStop(t.Context(), s.repo)
	if err != nil || !ok || view.Reason != "inverse-timeout" || !view.Paged || view.LastEligibleManifest != base.Legs["exact"] || view.Recovery != rec.ID || view.Train != rec.Failed {
		t.Errorf("LineStop = %+v, %v, %v", view, ok, err)
	}
	// Re-reads page and post nothing more.
	n := len(s.comments(s.e))
	s.tick()
	s.tick()
	if len(s.pager.lineStopPages()) != 1 || len(s.comments(s.e)) != n {
		t.Error("the stop was announced again")
	}
}

func TestLineStop_CommittedBeforePage(t *testing.T) { // REC-4
	t.Parallel()
	s := newScene(t, nil)
	s.pager.fail(errors.New("pager down"))
	s.until(100, "an inverse is asked for", func() bool { return len(s.inv.submitted()) == 1 })
	s.clock.Advance(25 * time.Hour)
	s.mustReread() // the stop is decided and committed here; the owner is not asked in this re-read
	if st := s.sched().Stop; st == nil || st.Paged || len(s.pager.tried) != 0 {
		t.Fatalf("stop = %+v, pages tried = %+v: the owner was paged by the re-read that stopped the line", st, s.pager.tried)
	}
	for range 3 {
		s.clock.Advance(time.Minute)
		if err := s.reread(); err == nil {
			t.Fatal("a re-read whose page failed returned nil")
		}
		if st := s.sched().Stop; st == nil || st.Paged {
			t.Fatalf("stop = %+v: Paged was set though the page failed", st)
		}
	}
	// The pager comes back: the same key goes through, and Paged is set.
	s.pager.fail(nil)
	s.tick()
	pages := s.pager.lineStopPages()
	if len(pages) != 1 || !s.sched().Stop.Paged {
		t.Fatalf("pages = %+v, stop = %+v", pages, s.sched().Stop)
	}
	var keys []string
	for _, p := range s.pager.tried {
		if p.Reason == union.ReasonLineStop && !slices.Contains(keys, p.Key) {
			keys = append(keys, p.Key)
		}
	}
	if len(keys) != 1 {
		t.Errorf("the retries used %d different keys: %v", len(keys), keys)
	}
}

func TestLineStop_ResumesOnlyOnQualifiedTrain(t *testing.T) { // REC-4
	t.Parallel()
	s := stoppedScene(t)
	s.tick()
	// A new candidate that is bad: its train blocks, and the stop stays.
	s.failedSHA = sha(7)
	s.trees.set(sha(7), mkTree(t, s.flags))
	s.built[sha(7)] = digest(7)
	s.bad[sha(7)] = true
	stopSeq := s.sched().Seq
	s.until(60, "a train runs on the new candidate", func() bool { return s.sched().Seq == stopSeq+1 && s.sched().Current == "" })
	if s.sched().Stop == nil || s.hasRecovery(stopSeq+1) {
		t.Fatalf("schedule = %+v: a blocked train cleared the stop or began a recovery", s.sched())
	}
	if got := s.train(stopSeq + 1); got.State != "blocked" || got.RecoveryStarted {
		t.Fatalf("train = %+v", got)
	}
	if _, ok, _ := s.svc.LineStop(t.Context(), s.repo); !ok {
		t.Fatal("the line is not stopped")
	}
	// A candidate that is good: its train qualifies, and that clears the stop.
	s.failedSHA = sha(8)
	s.trees.set(sha(8), mkTree(t, s.flags))
	s.built[sha(8)] = digest(8)
	f := s.newFeature("f", "prereq") // E is parked by now: a new feature rides the train, and gets its receipt
	s.pass(f, "run-f")
	s.clock.Advance(3 * time.Hour)
	s.until(60, "the line resumes", func() bool { return s.sched().Stop == nil })
	q := s.train(s.sched().Seq)
	if q.State != "qualified" || q.Candidate.SHA != sha(8) {
		t.Fatalf("train = %+v", q)
	}
	if got := s.audits("line-resumed"); len(got) != 1 || got[0].Subject.ID != q.ID || got[0].Attrs["reason"] != "inverse-timeout" {
		t.Errorf("line-resumed audits = %+v", got)
	}
	cs := s.comments(f)
	if body := cs[len(cs)-1].Body; !strings.HasPrefix(body, q.marker("qualified")) || !strings.Contains(body, "Line stop cleared") {
		t.Errorf("the qualified receipt lacks the line:\n%s", body)
	}
	if _, ok, _ := s.svc.LineStop(t.Context(), s.repo); ok {
		t.Error("the line is still stopped")
	}
	if le := s.sched().LastEligible; le == nil || le.Train != q.ID {
		t.Errorf("last eligible = %+v", le)
	}
}

func TestLineStop_NoRecoveryWhileStopped(t *testing.T) { // REC-4
	t.Parallel()
	s := stoppedScene(t)
	s.tick()
	s.failedSHA = sha(7)
	s.trees.set(sha(7), mkTree(t, s.flags))
	s.built[sha(7)] = digest(7)
	s.bad[sha(7)] = true
	stopSeq := s.sched().Seq
	s.until(60, "a train blocks", func() bool { return s.sched().Seq == stopSeq+1 && s.sched().Current == "" })
	for range 5 {
		s.tick()
	}
	if s.hasRecovery(stopSeq+1) || s.sched().Recovery != "" || len(s.seqsOfKind("probe")) != 3 {
		t.Error("a recovery began while the line was stopped")
	}
	if got := s.audits("recovery-started"); len(got) != 1 {
		t.Errorf("recovery-started audits = %d, want the first only", len(got))
	}
	// The blocked train is carried as ever.
	if s.train(stopSeq+1).State != "blocked" {
		t.Errorf("the train = %+v", s.train(stopSeq+1))
	}
}

func TestLineStop_NewCandidateDiscoveredWithoutNewWork(t *testing.T) { // REC-4
	t.Parallel()
	s := stoppedScene(t)
	s.tick()
	seq := s.sched().Seq
	before := s.cands.calls.Load()
	// The same candidate and policy: a candidate is read each time, and no row is written.
	for range 3 {
		s.clock.Advance(3 * time.Hour)
		s.mustReread()
	}
	if s.sched().Seq != seq || s.cands.calls.Load() <= before {
		t.Errorf("seq %d -> %d, candidate reads %d -> %d", seq, s.sched().Seq, before, s.cands.calls.Load())
	}
	// E is carried, so a train of carried features alone would be skipped: a stopped line starts one all the same.
	s.failedSHA = sha(8)
	s.trees.set(sha(8), mkTree(t, s.flags))
	s.built[sha(8)] = digest(8)
	s.clock.Advance(3 * time.Hour)
	s.mustReread()
	v := s.train(s.sched().Seq)
	if v.Seq != seq+1 || v.State != "running" || len(v.Features) != 1 || v.Features[0].Node != s.e.issue.NodeID || v.Candidate.SHA != sha(8) {
		t.Fatalf("train = %+v", v)
	}
	// A changed policy counts as well.
	s2 := stoppedScene(t)
	s2.tick()
	s2.pol.set(policyView(sha(20), sha(11), unionGate("unit", sha(12), true), unionGate("e2e", sha(13), true), unionGate("lint", sha(14), false)))
	s2.setActive(sha(20))
	s2.clock.Advance(3 * time.Hour)
	stopSeq := s2.sched().Seq
	s2.mustReread()
	if v2 := s2.train(s2.sched().Seq); v2.Seq != stopSeq+1 || v2.Kind != "" || v2.State != "running" || v2.Candidate.SHA != sha(6) {
		t.Fatalf("train = %+v: a changed policy did not start a train", v2)
	}
}

// rawPut replaces the payload of a row, as damage does.
func (r *rig) rawPut(id string, payload []byte) {
	r.t.Helper()
	err := r.st.Tx(r.t.Context(), func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindTrain, id)
		if err != nil {
			return err
		}
		row.Payload = payload
		_, err = tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) rowBytes(id string) []byte {
	r.t.Helper()
	row, ok := r.rowRaw(id)
	if !ok {
		r.t.Fatalf("no row %s", id)
	}
	return row.Payload
}

func TestLineStop_DamagedRunningTrain(t *testing.T) { // REC-4
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	id := "train:" + repoHex(r.repo) + ":1"
	r.tamper(id, func(m jsonObject) { m.set("surprise", 1) })
	damaged := bytes.Clone(r.rowBytes(id))
	jobs := len(r.disp.all())
	r.mustReread()
	s := r.sched()
	if s.Stop == nil || s.Stop.Reason != "train-row-damaged" || s.Stop.Train != trainID(r, 1) || s.Current != "" || s.Stop.Paged {
		t.Fatalf("schedule = %+v", s)
	}
	if !bytes.Equal(r.rowBytes(id), damaged) {
		t.Error("the damaged row was rewritten")
	}
	if len(r.disp.all()) != jobs {
		t.Error("the damaged train was dispatched on")
	}
	// The owner is told by the next re-read, and the line starts again on a changed candidate.
	r.tick()
	if pages := r.pager.lineStopPages(); len(pages) != 1 || pages[0].Stop.Reason != "train-row-damaged" {
		t.Errorf("pages = %+v", pages)
	}
	if !bytes.Equal(r.rowBytes(id), damaged) {
		t.Error("the damaged row was rewritten after the page")
	}
}

func TestLineStop_DamagedRecoveryRow(t *testing.T) { // REC-4
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.until(40, "the recovery began", func() bool { return r.sched().Recovery != "" })
	id := "rec:" + repoHex(r.repo) + ":1"
	r.rawPut(id, []byte(`{"v":1,"surprise":true}`))
	damaged := bytes.Clone(r.rowBytes(id))
	r.mustReread()
	s := r.sched()
	if s.Stop == nil || s.Stop.Reason != "recovery-row-damaged" || s.Stop.Train != trainID(r, 1) || s.Recovery != "" || s.Current != "" {
		t.Fatalf("schedule = %+v", s)
	}
	if !bytes.Equal(r.rowBytes(id), damaged) {
		t.Error("the damaged recovery row was rewritten")
	}
}

func TestLineStop_ScheduleRewound(t *testing.T) { // REC-4
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(allSuccess)
	r.finishTrain()
	row1 := bytes.Clone(r.rowBytes("train:" + repoHex(r.repo) + ":1"))
	// The schedule is restored from an older copy: it does not know of train 1.
	r.tamper("sched:"+repoHex(r.repo), func(m jsonObject) { m.set("seq", 0) })
	r.mustReread()
	s := r.sched()
	if s.Stop == nil || s.Stop.Reason != "schedule-rewound" || s.Seq != 1 || s.Stop.Train != trainID(r, 1) {
		t.Fatalf("schedule = %+v", s)
	}
	if !bytes.Equal(r.rowBytes("train:"+repoHex(r.repo)+":1"), row1) {
		t.Error("a train row was overwritten")
	}
	if got := r.audits("line-stop"); len(got) != 1 || got[0].Attrs["reason"] != "schedule-rewound" {
		t.Errorf("line-stop audits = %+v", got)
	}
	// A train after it is numbered after every row.
	a2 := r.newFeature("a2", "featB")
	r.pass(a2, "run-a2")
	r.cands.set(union.Candidate{SHA: sha(4), ArtifactDigest: digest(2)}, nil)
	r.trees.set(sha(4), mkTree(t, r.flags))
	r.clock.Advance(3 * time.Hour)
	r.mustReread()
	if v := r.train(2); v.Seq != 2 {
		t.Errorf("train = %+v", v)
	}
}

func TestLineStop_ScheduleHoleDetectedLazily(t *testing.T) { // REC-4
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(allSuccess)
	r.finishTrain()
	// A row of train 3 exists although the schedule knows of 1 and train 2 has none: a hole.
	copy3 := bytes.Clone(r.rowBytes("train:" + repoHex(r.repo) + ":1"))
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, store.Row{Kind: store.KindTrain, ID: "train:" + repoHex(r.repo) + ":3", Repo: string(r.repo), SchemaVersion: 1, Payload: copy3}, 0, "")
		return perr
	})
	if err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(3 * time.Hour)
	r.mustReread() // train 2 has no row: nothing is found yet, and a skipped train 2 is written
	r.wantState(2, "skipped")
	if r.sched().Stop != nil {
		t.Fatal("the hole was found before the schedule reached it")
	}
	r.clock.Advance(3 * time.Hour)
	r.mustReread() // the next load sees train 3's row after the schedule's last
	if s := r.sched(); s.Stop == nil || s.Stop.Reason != "schedule-rewound" || s.Seq != 3 {
		t.Fatalf("schedule = %+v", s)
	}
	if !bytes.Equal(r.rowBytes("train:"+repoHex(r.repo)+":3"), copy3) {
		t.Error("the row of train 3 was overwritten")
	}
}

func TestLineStop_DamagedScheduleRebuiltViaPoll(t *testing.T) { // REC-4
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(allSuccess)
	r.finishTrain()
	id := "sched:" + repoHex(r.repo)
	oldEpoch := r.sched().Epoch
	// Truly broken: a field of the wrong type (the store admits only JSON objects). A well-formed row this version does
	// not know fails closed instead (see TestSchedule_UnknownRowFailsClosed).
	garbage := []byte(`{"v":1,"pending":"broken"}`)
	r.rawPut(id, garbage)
	sum := sha256.Sum256(r.rowBytes(id))
	// No re-read is queued: the loop finished every one asked for. The poll alone finds the damage, wakes the re-read and
	// reports the damage.
	key := loop.TrainSubject(forgeName, r.repo)
	if txErr := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		sub, gerr := tx.GetSubject(ctx, key)
		if gerr != nil {
			return gerr
		}
		sub.Done, sub.Outstanding = sub.Wanted, ""
		_, perr := tx.PutSubject(ctx, sub, sub.Version)
		return perr
	}); txErr != nil {
		t.Fatal(txErr)
	}
	err := r.svc.Task().Run(t.Context())
	if !errors.Is(err, union.ErrCorrupt) {
		t.Fatalf("poll = %v, want ErrCorrupt", err)
	}
	var wanted bool
	if txErr := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		sub, gerr := tx.GetSubject(ctx, loop.TrainSubject(forgeName, r.repo))
		wanted = gerr == nil && sub.Wanted > sub.Done
		return nil
	}); txErr != nil || !wanted {
		t.Fatalf("no re-read was asked for: %v", txErr)
	}
	r.mustReread()
	s := r.sched()
	if s.Stop == nil || s.Stop.Reason != "schedule-damaged" || s.Seq != 1 || s.Epoch == "" || s.Epoch == oldEpoch || s.LastEligible != nil || len(s.Pending) != 0 {
		t.Fatalf("schedule = %+v", s)
	}
	got := r.audits("line-stop")
	if len(got) != 1 || got[0].Attrs["damaged_digest"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("line-stop audits = %+v", got)
	}
	// The other writers keep failing closed.
	if err = r.observe(r.feats["a"], "run-x"); err != nil {
		t.Errorf("the observer on a rebuilt schedule: %v", err)
	}
	r.rawPut(id, garbage)
	if err = r.observe(r.feats["a"], "run-y"); !errors.Is(err, union.ErrCorrupt) {
		t.Errorf("the observer on a damaged schedule = %v, want ErrCorrupt", err)
	}
	if _, err = r.svc.AssignContractTrain(t.Context(), r.repo, "c", sha(14)); !errors.Is(err, union.ErrCorrupt) {
		t.Errorf("AssignContractTrain on a damaged schedule = %v, want ErrCorrupt", err)
	}
}

func TestLineStop_LastEligibleNeverAProbe(t *testing.T) { // REC-4
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxProbes = 1 }})
	for _, f := range []*feature{r.newFeature("a", "featA"), r.newFeature("b", "featB"), r.newFeature("c", "prereq")} {
		r.pass(f, "run-"+f.key)
	}
	r.ci(failsWhen("featB"))
	r.startTrain()
	r.settled()
	if got := r.stopReason(); got != "probe-cap" {
		t.Fatalf("stop = %q", got)
	}
	probes := r.seqsOfKind("probe")
	if len(probes) != 1 || r.train(probes[0]).State != "qualified" {
		t.Fatalf("probes = %v: want one good probe", probes)
	}
	if s := r.sched(); s.LastEligible != nil || s.Stop.LastEligible != "" {
		t.Errorf("schedule = %+v: a probe became the last eligible train", s)
	}
}

func TestLineStop_LostStoreNewEpochNoKeyReuse(t *testing.T) { // REC-4
	t.Parallel()
	r, _ := oneFeatureTrain(t)
	r.startTrain()
	r.ci(allSuccess)
	v1 := r.finishTrain()
	keys := map[string]bool{}
	for _, j := range r.disp.unique() {
		keys[j.Key] = true
	}
	epoch1 := r.sched().Epoch
	if epoch1 == "" || !strings.Contains(r.disp.unique()[0].Key, epoch1) {
		t.Fatalf("epoch = %q, key = %s", epoch1, r.disp.unique()[0].Key)
	}
	// The store is lost: nothing in it, and the same repository and feature come back.
	fresh, err := memstore.New(r.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	d := r.deps()
	d.Store = fresh
	d.Rand = &counterRand{n: 100}
	svc, err := union.New(d, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.st, r.svc = fresh, svc
	r.setActive(sha(10))
	r.pass(r.feats["a"], "run-a")
	r.clock.Advance(3 * time.Hour)
	r.startTrain()
	r.ci(allSuccess)
	v2 := r.finishTrain()
	if v2.ID != v1.ID {
		t.Fatalf("the rebuilt train is %s, want the same train ID %s: that is the case", v2.ID, v1.ID)
	}
	if s := r.sched(); s.Epoch == "" || s.Epoch == epoch1 || s.Stop != nil {
		t.Fatalf("schedule = %+v", s)
	}
	newKeys := 0
	for _, j := range r.disp.unique() {
		if !keys[j.Key] {
			newKeys++
		}
	}
	if newKeys != len(keys) {
		t.Errorf("%d of %d keys of the rebuilt train are new: a key was reused", newKeys, len(keys))
	}
	if v1.marker("qualified") == v2.marker("qualified") {
		t.Error("the receipt markers are the same")
	}
}

func TestRecovery_HaltDefersEffects(t *testing.T) { // SEC-6
	t.Parallel()
	t.Run("dispatch", func(t *testing.T) {
		t.Parallel()
		r, _, _, _ := threeFeatures(t)
		r.ci(failsWhen("featB"))
		r.startTrain()
		r.until(40, "a probe began", func() bool { s := r.sched(); return s.Recovery != "" && s.Current != "" })
		jobs := len(r.disp.all())
		r.halt.halted.Store(true)
		r.clock.Advance(time.Minute)
		var re *loop.RetryError
		if err := r.reread(); !errors.As(err, &re) || !re.Deferred || !errors.Is(err, loop.ErrHalted) {
			t.Fatalf("err = %v, want a deferred halt", err)
		}
		if len(r.disp.all()) != jobs {
			t.Error("a probe was dispatched while halted")
		}
		r.halt.halted.Store(false)
		r.settled()
	})
	t.Run("inverse and page", func(t *testing.T) {
		t.Parallel()
		s := newScene(t, nil)
		s.until(100, "the inverse is decided", func() bool {
			return s.hasRecovery(2) && s.recovery(2).Inverse != nil && s.recovery(2).Inverse.Unsubmitted
		})
		s.halt.halted.Store(true)
		s.clock.Advance(time.Minute)
		var re *loop.RetryError
		if err := s.reread(); !errors.As(err, &re) || !re.Deferred {
			t.Fatalf("err = %v, want a deferred halt", err)
		}
		if len(s.inv.submitted()) != 0 {
			t.Error("an inverse was asked for while halted")
		}
		s.halt.halted.Store(false)
		s.until(10, "the inverse is asked for", func() bool { return len(s.inv.submitted()) == 1 })
		s.clock.Advance(25 * time.Hour)
		s.mustReread()
		s.halt.halted.Store(true)
		s.clock.Advance(time.Minute)
		if err := s.reread(); !errors.As(err, &re) || !re.Deferred {
			t.Fatalf("err = %v, want a deferred halt", err)
		}
		if len(s.pager.lineStopPages()) != 0 || len(s.pager.tried) != 0 && s.pager.tried[len(s.pager.tried)-1].Reason == union.ReasonLineStop {
			t.Error("the owner was paged while halted")
		}
		s.halt.halted.Store(false)
		s.tick()
		if len(s.pager.lineStopPages()) != 1 {
			t.Error("the page did not go after the halt")
		}
	})
}

func TestRecovery_ProbeDoesNotHoldContractAssignment(t *testing.T) { // PIP-9
	t.Parallel()
	r, _, _, _ := threeFeatures(t)
	// Train 1 qualifies and contains the expand merge.
	r.startTrain()
	r.ci(allSuccess)
	if v := r.finishTrain(); v.State != "qualified" {
		t.Fatalf("train 1 = %s", v.State)
	}
	d := r.newFeature("d", "featA")
	r.cands.set(union.Candidate{SHA: sha(3), ArtifactDigest: digest(1)}, nil)
	r.clock.Advance(3 * time.Hour)
	r.pass(d, "run-d")
	r.startTrain()
	r.ci(failsWhen("featA"))
	r.until(40, "the failed train began a recovery", func() bool { return r.sched().Recovery != "" })
	// Train 3 is the next to run: it will be the recovery's first probe.
	assigned, err := r.svc.AssignContractTrain(t.Context(), r.repo, "c1", expandMerge)
	if err != nil || !strings.HasSuffix(assigned, ":3") {
		t.Fatalf("assigned %q, %v", assigned, err)
	}
	r.until(40, "the probe ran", func() bool { return r.hasTrain(3) && r.train(3).State != "running" })
	if p := r.train(3); p.Kind != "probe" || p.State == "aborted" {
		t.Fatalf("train 3 = %+v: the assignment aborted it, or it is no probe", p)
	}
	again, err := r.svc.AssignContractTrain(t.Context(), r.repo, "c1", expandMerge)
	if err != nil || again == assigned {
		t.Fatalf("assigned %q again, %v: a probe holds no change", again, err)
	}
	// A qualified train that is a replacement is no evidence of an expand either, and the evidence stays train 1's.
	r.settled()
	ev, err := r.svc.ExpandEvidence(t.Context(), r.repo, nonswitch.Record{Change: "x"}, expandMerge)
	if err != nil || ev.Train != trainID(r, 1) || !ev.Qualified {
		t.Errorf("evidence = %+v, %v", ev, err)
	}
}

func TestLineStop_DamagedRecoveryTrainKeepsTheRecovery(t *testing.T) { // REC-4
	t.Parallel()
	s := newScene(t, nil)
	s.until(100, "a probe is running", func() bool {
		x := s.sched()
		return x.Current != "" && x.Recovery != "" && len(s.seqsOfKind("probe")) > 0 && s.train(s.sched().Seq).Kind == "probe"
	})
	before := s.sched()
	probe := before.Seq
	finished := map[string]int{}
	for _, p := range before.Pending {
		finished[p.Node] = p.Finished
	}
	s.rawPut("train:"+repoHex(s.repo)+":"+strconv.Itoa(probe), []byte(`{"v":1,"surprise":true}`))
	s.mustReread()
	s.tick()
	x := s.sched()
	failed := s.train(2)
	if x.Stop == nil || x.Stop.Reason != "train-row-damaged" || x.Stop.Train != failed.ID || x.Recovery != "" || x.Current != "" {
		t.Fatalf("schedule = %+v", x)
	}
	if x.Stop.Candidate.SHA != failed.Candidate.SHA {
		t.Errorf("stop candidate = %+v, want the recovery's", x.Stop.Candidate)
	}
	if !slices.Contains(x.Stop.FailingChecks, "unit") {
		t.Errorf("failing checks = %v, want the failed train's", x.Stop.FailingChecks)
	}
	if got := s.recovery(2).Phase; got != "stopped" {
		t.Errorf("recovery phase = %q", got)
	}
	pages := s.pager.lineStopPages()
	if len(pages) != 1 || len(pages[0].Stop.Attempts) == 0 {
		t.Errorf("pages = %+v: the page has no attempts", pages)
	}
	for _, p := range x.Pending {
		if p.Node == s.e.issue.NodeID && p.Finished != finished[p.Node]+1 {
			t.Errorf("feature %s finished = %d, want %d", p.Node, p.Finished, finished[p.Node]+1)
		}
	}
	seq := x.Seq
	for range 4 {
		s.tick()
	}
	for n := seq + 1; s.hasTrain(n); n++ {
		if v := s.train(n); v.Kind == "" && v.Candidate.SHA == failed.Candidate.SHA {
			t.Errorf("train %d restarted the failed candidate as a normal train", n)
		}
	}
}

func TestLineStop_PendingFullKeyCarriesTheEpoch(t *testing.T) { // REC-4
	t.Parallel()
	r := newRigWith(t, rigOpts{cfg: func(c *union.Config) { c.MaxPending = 2 }})
	a := r.newFeature("a", "featA")
	r.pass(a, "run-a")
	r.ci(allSuccess)
	r.startTrain()
	r.finishTrain()
	fullKeys := func() []string {
		var out []string
		for _, k := range r.pager.keys() {
			if strings.HasPrefix(k, "union-page:pending-full:") {
				out = append(out, k)
			}
		}
		return out
	}
	fill := func(names ...string) {
		for _, n := range names {
			f := r.newFeature(n, "key"+n)
			r.pass(f, "run-"+n)
		}
		r.tick()
		r.tick()
	}
	fill("b", "c")
	before := fullKeys()
	if len(before) == 0 {
		t.Fatal("the full queue was not paged")
	}
	oldEpoch := r.sched().Epoch
	if !strings.Contains(before[0], oldEpoch) {
		t.Errorf("page key %q does not carry the epoch %s", before[0], oldEpoch)
	}
	// The schedule is lost and rebuilt, and its counter starts again: only the epoch keeps the key from repeating.
	r.rawPut("sched:"+repoHex(r.repo), []byte(`{"v":1,"pending":"broken"}`))
	r.mustReread()
	if r.sched().Epoch == oldEpoch {
		t.Fatal("the rebuilt schedule kept its epoch")
	}
	fill("d", "e")
	after := fullKeys()
	if len(after) <= len(before) {
		t.Fatalf("no pending-full page after the rebuild: %v", after)
	}
	for _, k := range after[len(before):] {
		if slices.Contains(before, k) {
			t.Errorf("page key %q repeats one used before the rebuild", k)
		}
	}
}

func TestLineStop_RepositoryTextBoundedInPageEscapedInReceipt(t *testing.T) { // SEC-1, REC-4
	t.Parallel()
	const keyA, keyB, badCheck = "a*b", "b*@x", "u*@x"
	r := newRig(t)
	r.flags[keyA], r.flags[keyB] = offBool, offBool
	r.trees.set(sha(3), mkTree(t, r.flags))
	a := r.newFeature("a", keyA)
	b := r.newFeature("b", keyB)
	c := r.newFeature("c", "prereq")
	for _, f := range []*feature{a, b, c} {
		r.pass(f, "run-"+f.key)
	}
	gates := func(rev string) union.PolicyView {
		return policyView(rev, sha(11), unionGate(badCheck, sha(12), true), unionGate("e2e", sha(13), true), unionGate("lint", sha(14), false))
	}
	r.pol.set(gates(sha(10)))
	r.ci(func(j union.Job) candidate.Conclusion {
		if j.Gate.CheckID == badCheck && flagVariant(j, keyB) == "on" {
			return candidate.ConclusionFailure
		}
		return candidate.ConclusionSuccess
	})
	r.startTrain()
	// The policy moves under the second probe, which has switches on: the stop names what was tried.
	r.until(60, "a probe with a switch runs", func() bool {
		s := r.sched()
		if s.Current == "" || r.train(s.Seq).Kind != "probe" {
			return false
		}
		for _, p := range r.recovery(1).Probes {
			if slices.Contains(p.Switches, keyA) || slices.Contains(p.Switches, keyB) {
				return true
			}
		}
		return false
	})
	r.pol.set(gates(sha(20)))
	r.setActive(sha(20))
	r.tick()
	r.tick()
	pages := r.pager.lineStopPages()
	if len(pages) != 1 {
		t.Fatalf("pages = %+v", pages)
	}
	if !slices.Equal(pages[0].Stop.FailingChecks, []string{badCheck}) {
		t.Errorf("the page's failing checks = %v, want %q unchanged", pages[0].Stop.FailingChecks, badCheck)
	}
	var switches []string
	for _, at := range pages[0].Stop.Attempts {
		switches = append(switches, at.Switches...)
	}
	if !slices.Contains(switches, keyA) && !slices.Contains(switches, keyB) {
		t.Fatalf("the page's attempts hold switches %v, want the repository's keys unchanged", switches)
	}
	for _, k := range switches {
		if !slices.Contains([]string{keyA, keyB, "prereq"}, k) {
			t.Errorf("page switch %q was altered", k)
		}
	}
	bodies := lineStopReceipts(r, a, b, c)
	if len(bodies) == 0 {
		t.Fatal("no line-stop receipt was posted")
	}
	if !slices.ContainsFunc(bodies, func(b string) bool { return strings.Contains(b, `u\x2a\x40x`) }) {
		t.Errorf("no receipt shows the check escaped: %q", bodies[0])
	}
	for _, body := range bodies {
		if strings.Contains(body, "@x") || strings.Contains(body, badCheck) || strings.Contains(body, keyA) || strings.Contains(body, keyB) {
			t.Errorf("the receipt holds raw repository text:\n%s", body)
		}
	}
}

// lineStopReceipts are the bodies of the line-stop receipts on the features' issues.
func lineStopReceipts(r *rig, fs ...*feature) []string {
	var out []string
	for _, f := range fs {
		cs := r.comments(f)
		for i := range cs {
			if strings.Contains(cs[i].Body, "line-stop") {
				out = append(out, cs[i].Body)
			}
		}
	}
	return out
}

func TestLineStop_DamagedConfirmingProbeTrainKeepsTheRecovery(t *testing.T) { // REC-4, REC-2
	t.Parallel()
	s := newScene(t, nil)
	s.until(200, "a confirming probe is running", func() bool {
		x := s.sched()
		if x.Current == "" || x.Recovery == "" {
			return false
		}
		for _, p := range s.recovery(2).Probes {
			if p.Role == "confirm" && p.Verdict == "pending" {
				return true
			}
		}
		return false
	})
	probe := s.sched().Seq
	s.rawPut("train:"+repoHex(s.repo)+":"+strconv.Itoa(probe), []byte(`{"v":1,"surprise":true}`))
	s.mustReread()
	s.tick()
	x := s.sched()
	if x.Stop == nil || x.Stop.Reason != "train-row-damaged" {
		t.Fatalf("schedule = %+v", x)
	}
	rec := s.recovery(2)
	confirm := rec.Probes[soleProbe(t, rec, "confirm")]
	if confirm.Verdict != "inconclusive" {
		t.Errorf("confirming probe verdict = %q, want inconclusive", confirm.Verdict)
	}
	pages := s.pager.lineStopPages()
	if len(pages) != 1 {
		t.Fatalf("pages = %+v, want one", pages)
	}
	if !slices.ContainsFunc(pages[0].Stop.Attempts, func(a union.Attempt) bool { return a.Kind == "confirming-probe" }) {
		t.Errorf("attempts = %+v, want a confirming-probe attempt", pages[0].Stop.Attempts)
	}
	if _, _, err := s.svc.LineStop(t.Context(), s.repo); err != nil {
		t.Errorf("LineStop: %v", err)
	}
}
