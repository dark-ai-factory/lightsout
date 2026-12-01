// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

func (s *Service) now() time.Time { return s.cfg.Clock().UTC() }

func (s *Service) actor() audit.Actor {
	return audit.Actor{Kind: audit.ActorFactory, ID: "lightsout-union"}
}

// guard is the halt rule (SEC-6): called before every external write. While the installation is halted, or the state
// cannot be read, it returns a deferral that does not count as an attempt, and the caller makes no further effect.
func (s *Service) guard(ctx context.Context) error {
	halted, err := s.d.Halt.HaltedNow(ctx)
	if err != nil {
		return &loop.RetryError{After: s.cfg.PollEvery, Deferred: true, Err: errors.Join(loop.ErrHalted, fmt.Errorf("read halt state: %w", err))}
	}
	if halted {
		return &loop.RetryError{After: s.cfg.PollEvery, Deferred: true, Err: loop.ErrHalted}
	}
	return nil
}

// qualWrite is a [qualRow] to put if it is absent: the earliest qualified train of a manifest keeps it.
type qualWrite struct {
	manifest string
	seq      int
}

// manifestWrite is a manifest row to put if it is absent.
type manifestWrite struct {
	id     string
	digest string // the envelope digest the train recorded
	raw    []byte
}

// reread is one re-read of one repository's schedule. Its external effects all come before the function it returns,
// and every one of them is idempotent, so a re-read that fails at any point is simply run again (NFR-5).
type reread struct {
	s    *Service
	repo forge.RepoID
	now  time.Time

	held   heldRow
	sched  scheduleRow
	before []byte // the schedule as read, encoded

	// cur is the running train, or nil.
	cur       *loadedTrain
	curBefore []byte

	// Writes. A train row put by a re-read is either cur (changed) or newTrain (created).
	newTrain     *trainRow
	newManifests []manifestWrite
	// qualWrites and featWrites are the durable rows a finished train adds: its exact manifest, and the latest train of
	// each of its features.
	qualWrites []qualWrite
	featWrites []featureRow
	// expandWrites are the expand rows of the merges this re-read's qualified train resolved (PIP-9): put only if absent.
	expandWrites []expandRow
	// tassignSeq, tassignHeld and tassignRead are the train assignment index phasesHold read, for check to fence.
	tassignSeq  int
	tassignHeld heldRow
	tassignRead bool
	// wake asks for another re-read of the train subject when the transaction commits: a train that just began has
	// jobs to send.
	wake   bool
	audits []audit.Record
	// fence is the policy revision the transaction holds the active-policy row against, or "".
	fence string

	// rec is the recovery in progress (or the one this re-read began or ended), with the row as it was read: recHeld is
	// the zero value and recBefore nil for a recovery this re-read began.
	rec       *recoveryRow
	recHeld   heldRow
	recBefore []byte
	// What load found damaged or behind, for run to stop the line on (REC-4): the running train's ID when its row is
	// damaged, whether the recovery row is, the highest train row when the schedule is behind them, and the digest of a
	// schedule payload that did not decode.
	damagedTrain  string
	recDamaged    bool
	rewound       int
	damagedDigest string
	// owedWrites are the recovery rows whose owed announcements this re-read posted: each is put marked announced.
	owedWrites []owedWrite
	// stopNow says this re-read set the line stop: it is paged by a later re-read, after the stop is committed (REC-4).
	stopNow bool
	// carried are the nodes whose carried count this re-read already raised for a finished train.
	carried map[string]bool
	// notes are extra receipt lines of a train's receipts, by train ID.
	notes map[string][]string
}

// RereadTrain re-reads one repository's schedule (PIP-11). It reads the schedule and the running train, advances the
// train or decides whether a train is due and starts one, and returns the function that records the result in the
// loop's transaction.
func (s *Service) RereadTrain(ctx context.Context, repo forge.RepoID) (func(ctx context.Context, tx store.Txn) error, error) {
	r := &reread{s: s, repo: repo, now: s.now(), carried: map[string]bool{}, notes: map[string][]string{}}
	if err := s.d.Store.Tx(ctx, r.load); err != nil {
		return nil, err
	}
	if err := r.run(ctx); err != nil {
		return nil, err
	}
	return r.finish(), nil
}

func (r *reread) load(ctx context.Context, tx store.Txn) error {
	// The transaction function may run again: nothing a former run found stays.
	r.cur, r.curBefore, r.rec, r.recHeld, r.recBefore = nil, nil, nil, heldRow{}, nil
	r.damagedTrain, r.recDamaged, r.rewound, r.damagedDigest = "", false, 0, ""
	var err error
	if r.held, err = getRow(ctx, tx, scheduleRowID(r.repo)); err != nil {
		return err
	}
	if r.sched, err = r.s.decodeSchedule(r.held, r.repo); err != nil {
		if !errors.Is(err, errRebuild) || !r.held.exists {
			// A row that is well formed but not this version's (an unknown field, another version) fails closed: nothing is
			// written over it, as nothing was before recovery (REC-4).
			return err
		}
		// A damaged schedule is rebuilt, never trusted (REC-4): the line stops, and the old payload is named by its digest.
		sum := sha256.Sum256(r.held.row.Payload)
		r.damagedDigest = hex.EncodeToString(sum[:])
		if r.sched, err = r.s.freshSchedule(r.repo); err != nil {
			return err
		}
		r.before = nil
	} else if r.before, err = json.Marshal(r.sched); err != nil {
		return err
	}
	// A train row after the schedule's last means the schedule is behind them (a store restored from an older copy, a
	// lost write): it never overwrites one (puts of new trains are create-only), it stops the line. Holes are found one
	// load at a time.
	if r.rewound, err = r.highestAfter(ctx, tx, r.sched.Seq); err != nil {
		return err
	}
	if r.rewound > 0 || r.damagedDigest != "" {
		return nil
	}
	if r.sched.Current != "" {
		if cerr := r.loadCurrent(ctx, tx); cerr != nil {
			return cerr
		}
	}
	if r.sched.Recovery != "" {
		if rerr := r.loadRecovery(ctx, tx); rerr != nil {
			return rerr
		}
	}
	r.checkBinding()
	return nil
}

// checkBinding treats as a damaged recovery any state in which the schedule, the running train and the recovery row do
// not agree on whose train is running (REC-4): a probe or replacement that belongs to another recovery, a recovery whose
// current train is not the running one, a running replacement that is not the recovery's own, a recovery that already
// ended but is still pointed to.
func (r *reread) checkBinding() {
	if r.recDamaged {
		return
	}
	if r.rec != nil && (r.rec.Phase == phaseRecovered || r.rec.Phase == phaseStopped) {
		r.recDamaged = true
		return
	}
	if r.cur != nil && r.cur.row.Kind == "" {
		// A normal train never runs beside a recovery, and a row that names a recovery is not a normal one.
		if r.rec != nil || r.cur.row.Recovery != "" {
			r.recDamaged = true
		}
		return
	}
	if r.cur == nil {
		return
	}
	t := &r.cur.row
	if r.rec == nil || t.Recovery != r.rec.ID || r.rec.Current != r.sched.Current || (t.Kind == kindReplacement && t.ID != r.rec.Replacement) {
		if r.rec != nil {
			r.recDamaged = true
		}
		// With no recovery loaded at all, damaged() already stops the line on the running recovery train.
	}
}

// loadCurrent loads the running train. A damaged row is recorded for run to stop the line on, and never rewritten.
func (r *reread) loadCurrent(ctx context.Context, tx store.Txn) error {
	seq, ok := seqOf(r.repo, r.sched.Current)
	if !ok {
		r.damagedTrain = r.sched.Current
		return nil
	}
	lt, err := r.s.loadTrain(ctx, tx, r.repo, seq)
	if errors.Is(err, ErrCorrupt) {
		r.damagedTrain = r.sched.Current
		return nil
	}
	if err != nil {
		return err
	}
	if lt.row.State != stateRunning {
		r.damagedTrain = r.sched.Current
		return nil
	}
	r.cur = &lt
	r.curBefore, err = json.Marshal(lt.row)
	return err
}

// loadRecovery loads the recovery in progress. A damaged or missing row is recorded for run to stop the line on.
func (r *reread) loadRecovery(ctx context.Context, tx store.Txn) error {
	seq, ok := recoverySeqOf(r.repo, r.sched.Recovery)
	if !ok {
		r.recDamaged = true
		return nil
	}
	h, err := getRow(ctx, tx, recoveryRowID(r.repo, seq))
	if errors.Is(err, ErrCorrupt) || (err == nil && !h.exists) {
		r.recDamaged = true
		return nil
	}
	if err != nil {
		return err
	}
	rec, err := r.s.decodeRecovery(h, r.repo, seq)
	if errors.Is(err, ErrCorrupt) {
		r.recDamaged = true
		return nil
	}
	if err != nil {
		return err
	}
	r.rec, r.recHeld = &rec, h
	r.recBefore, err = json.Marshal(rec)
	return err
}

// highestAfter is the highest train row there is above seq, or 0 when the row after seq is not there. It probes by
// doubling, then halves: at most about 2*log2(n) reads, and one read when nothing is wrong.
func (r *reread) highestAfter(ctx context.Context, tx store.Txn, seq int) (int, error) {
	exists := func(n int) (bool, error) {
		h, err := getRow(ctx, tx, trainRowID(r.repo, n))
		return h.exists, err
	}
	if seq >= math.MaxInt32 {
		return 0, nil
	}
	ok, err := exists(seq + 1)
	if err != nil || !ok {
		return 0, err
	}
	lo, step := seq+1, 1
	hi := 0
	for hi == 0 {
		n := min(lo+step, math.MaxInt32)
		ok, err = exists(n)
		if err != nil {
			return 0, err
		}
		switch {
		case ok && n == math.MaxInt32:
			return n, nil
		case ok:
			lo, step = n, step*2
		default:
			hi = n
		}
	}
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if ok, err = exists(mid); err != nil {
			return 0, err
		}
		if ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo, nil
}

func (r *reread) run(ctx context.Context) error {
	if err := r.announceOwed(ctx); err != nil {
		return err
	}
	if st := r.sched.Stop; st != nil && !st.Paged && !r.stopNow {
		// The stop was committed by an earlier re-read: the owner is told now, and only now (REC-4).
		if err := r.notifyStop(ctx); err != nil {
			return err
		}
	}
	switch full := len(r.sched.Pending) >= r.s.cfg.MaxPending; {
	case full && !r.sched.PendingFull:
		r.sched.PendingFull = true
		r.sched.FullEpoch++
	case !full && r.sched.PendingFull:
		r.sched.PendingFull = false
	}
	if r.sched.PendingFull {
		// Once per time the queue fills: the epoch is in the key, so a queue that fills again pages again.
		key := "union-page:pending-full:" + repoHex(r.repo) + ":" + strconv.Itoa(r.sched.FullEpoch)
		if r.sched.Epoch != "" {
			key = "union-page:pending-full:" + r.sched.Epoch + ":" + repoHex(r.repo) + ":" + strconv.Itoa(r.sched.FullEpoch)
		}
		if err := r.s.page(ctx, Page{Key: key, Repo: r.repo, Reason: ReasonPendingFull}); err != nil {
			return err
		}
	}
	var err error
	switch {
	case r.damaged():
		err = r.stopDamaged(ctx)
	case r.cur != nil:
		err = r.advance(ctx)
	case r.sched.Recovery != "":
		err = r.recover(ctx)
	default:
		err = r.idle(ctx)
	}
	if err != nil {
		return err
	}
	if len(r.sched.Pending) < r.s.cfg.MaxPending {
		r.sched.PendingFull = false
	}
	return nil
}

// page asks the owner's attention, once per key. The pager is required (REC-4).
func (s *Service) page(ctx context.Context, p Page) error {
	if err := s.guard(ctx); err != nil {
		return err
	}
	if err := s.d.Pager.Page(ctx, p); err != nil {
		return fmt.Errorf("page the owner: %w", err)
	}
	return nil
}

// finish returns the function the loop runs in its transaction: it checks that nothing moved since the read, holds
// the active-policy row when a verdict depends on it, puts the manifests, the train and the schedule, and appends the
// audit records, in that order.
func (r *reread) finish() func(ctx context.Context, tx store.Txn) error {
	return func(ctx context.Context, tx store.Txn) error {
		if r.wake {
			// The subject's lock before any row's (see loop.WantReread).
			if werr := loop.WantReread(ctx, tx, loop.TrainSubject(r.s.cfg.Forge, r.repo)); werr != nil {
				return fmt.Errorf("wake union: %w", werr)
			}
		}
		held, err := r.check(ctx, tx)
		if err != nil {
			return err
		}
		for _, m := range r.newManifests {
			if perr := r.putManifest(ctx, tx, m); perr != nil {
				return perr
			}
		}
		if perr := r.putTrains(ctx, tx); perr != nil {
			return perr
		}
		if perr := r.putRecovery(ctx, tx); perr != nil {
			return perr
		}
		if perr := r.putFinishRows(ctx, tx); perr != nil {
			return perr
		}
		r.sched.normalize()
		now, merr := json.Marshal(r.sched)
		if merr != nil {
			// A schedule that cannot be encoded is never written beside the train row it describes, nor skipped.
			return fmt.Errorf("encode the schedule row: %w", merr)
		}
		if !bytes.Equal(now, r.before) {
			r.sched.V = payloadVersion
			if perr := putRow(ctx, tx, scheduleRowID(r.repo), r.repo, r.sched, held); perr != nil {
				return perr
			}
		}
		for i := range r.audits {
			if _, aerr := tx.Append(ctx, r.audits[i]); aerr != nil {
				return fmt.Errorf("append union record: %w", aerr)
			}
		}
		return nil
	}
}

// check re-gets the rows the re-read read and fails with a conflict if any moved, and holds the active-policy row
// when the verdict depends on it. It returns the schedule row as it is now.
func (r *reread) check(ctx context.Context, tx store.Txn) (heldRow, error) {
	held, err := getRow(ctx, tx, scheduleRowID(r.repo))
	if err != nil {
		return heldRow{}, err
	}
	if held.version() != r.held.version() {
		return heldRow{}, fmt.Errorf("%w: the union schedule moved since it was read", store.ErrConflict)
	}
	if r.tassignRead {
		// This fences phasesHold, which reads outside the load transaction.
		cur, gerr := getRow(ctx, tx, trainAssignRowID(r.repo, r.tassignSeq))
		if gerr != nil {
			return heldRow{}, gerr
		}
		if cur.version() != r.tassignHeld.version() {
			return heldRow{}, fmt.Errorf("%w: the train's contract assignments moved since they were read", store.ErrConflict)
		}
	}
	if r.cur != nil {
		cur, gerr := getRow(ctx, tx, trainRowID(r.repo, r.cur.row.Seq))
		if gerr != nil {
			return heldRow{}, gerr
		}
		if cur.version() != r.cur.held.version() {
			return heldRow{}, fmt.Errorf("%w: the train moved since it was read", store.ErrConflict)
		}
	}
	if r.rec != nil {
		cur, gerr := getRow(ctx, tx, recoveryRowID(r.repo, r.rec.FailedSeq))
		if gerr != nil {
			return heldRow{}, gerr
		}
		if cur.version() != r.recHeld.version() {
			return heldRow{}, fmt.Errorf("%w: the recovery moved since it was read", store.ErrConflict)
		}
	}
	for i := range r.owedWrites {
		w := &r.owedWrites[i]
		cur, gerr := getRow(ctx, tx, recoveryRowID(r.repo, w.rec.FailedSeq))
		if gerr != nil {
			return heldRow{}, gerr
		}
		if cur.version() != w.held.version() {
			return heldRow{}, fmt.Errorf("%w: a recovery moved since it was read", store.ErrConflict)
		}
	}
	if r.fence != "" {
		// A policy activation that commits first moves the revision, and this transaction is then redone
		// (SEC-10, CON-2): a verdict is never recorded under a revision that is no longer the active one.
		row, gerr := tx.GetForShare(ctx, store.KindRepo, string(r.repo))
		if gerr != nil {
			return heldRow{}, fmt.Errorf("read the active policy row: %w", gerr)
		}
		if row.CurrentRevision != r.fence {
			return heldRow{}, fmt.Errorf("%w: the active policy moved since the train read it", store.ErrConflict)
		}
	}
	return held, nil
}

// putTrains puts the train row the re-read created and the one it changed.
func (r *reread) putTrains(ctx context.Context, tx store.Txn) error {
	if r.newTrain != nil {
		if err := putRow(ctx, tx, trainRowID(r.repo, r.newTrain.Seq), r.repo, *r.newTrain, heldRow{}); err != nil {
			return err
		}
	}
	if r.cur != nil {
		now, err := json.Marshal(r.cur.row)
		if err != nil {
			return fmt.Errorf("encode a train row: %w", err)
		}
		if !bytes.Equal(now, r.curBefore) {
			return putRow(ctx, tx, trainRowID(r.repo, r.cur.row.Seq), r.repo, r.cur.row, r.cur.held)
		}
	}
	return nil
}

// putRecovery puts the recovery row the re-read began or changed. A row the re-read began is created: it must not exist.
func (r *reread) putRecovery(ctx context.Context, tx store.Txn) error {
	for i := range r.owedWrites {
		w := &r.owedWrites[i]
		w.rec.normalize()
		if err := putRow(ctx, tx, recoveryRowID(r.repo, w.rec.FailedSeq), r.repo, w.rec, w.held); err != nil {
			return err
		}
	}
	if r.rec == nil {
		return nil
	}
	r.rec.normalize()
	now, err := json.Marshal(r.rec)
	if err != nil {
		return fmt.Errorf("encode the recovery row: %w", err)
	}
	if r.recBefore != nil && bytes.Equal(now, r.recBefore) {
		return nil
	}
	return putRaw(ctx, tx, recoveryRowID(r.repo, r.rec.FailedSeq), r.repo, now, r.recHeld)
}

// putFinishRows puts the durable rows of the train the re-read finished: the exact manifest of a qualified train, once,
// the expand merges it resolved, once each, and each feature's latest train.
func (r *reread) putFinishRows(ctx context.Context, tx store.Txn) error {
	for _, w := range r.qualWrites {
		held, err := getRow(ctx, tx, qualRowID(r.repo, w.manifest))
		if err != nil {
			return err
		}
		if held.exists {
			continue // the earliest qualified train of the manifest keeps it
		}
		q := qualRow{V: payloadVersion, Manifest: w.manifest, Seq: w.seq}
		if perr := putRow(ctx, tx, qualRowID(r.repo, w.manifest), r.repo, q, held); perr != nil {
			return perr
		}
	}
	for _, w := range r.expandWrites {
		held, err := getRow(ctx, tx, expandRowID(r.repo, w.Merge))
		if err != nil {
			return err
		}
		if held.exists {
			continue // the first train bound to the merge keeps it
		}
		if perr := putRow(ctx, tx, expandRowID(r.repo, w.Merge), r.repo, w, held); perr != nil {
			return perr
		}
	}
	for _, f := range r.featWrites {
		held, err := getRow(ctx, tx, featureRowID(r.repo, f.Node))
		if err != nil {
			return err
		}
		if perr := putRow(ctx, tx, featureRowID(r.repo, f.Node), r.repo, f, held); perr != nil {
			return perr
		}
	}
	return nil
}

// putManifest puts a manifest row if it is absent. A row that exists must hold the same manifest: manifests are
// immutable, and one that decodes to another ID, or does not decode, is corrupt.
func (r *reread) putManifest(ctx context.Context, tx store.Txn, m manifestWrite) error {
	held, err := getRow(ctx, tx, manifestRowID(r.repo, m.id))
	if err != nil {
		return err
	}
	if held.exists {
		have, derr := decodeManifestRow(held, m.id)
		if derr != nil {
			return derr
		}
		if env, eerr := have.Envelope(); eerr != nil || env.Digest != m.digest {
			return fmt.Errorf("%w: the manifest row was written meanwhile with other provenance", store.ErrConflict)
		}
		return nil
	}
	return putRaw(ctx, tx, manifestRowID(r.repo, m.id), r.repo, m.raw, held)
}

// record buffers a state-transition audit record for the train (AGT-6). It holds public data only.
func (r *reread) record(t *trainRow, from string) {
	attrs := map[string]string{
		"from": from, attrReason: t.Reason, "candidate": t.Candidate.SHA, "artifact": t.Candidate.Artifact,
		"policy_revision": t.Policy.Revision, "install_revision": t.Policy.InstallRevision, "proposal": t.ProposalRef,
		"fingerprint": t.Fingerprint, "features": strconv.Itoa(len(t.Features)),
	}
	if t.Kind != "" {
		attrs["kind"], attrs["recovery"] = t.Kind, t.Recovery
	}
	var legs []string
	for _, l := range candidate.Legs() {
		if id, ok := t.Legs[string(l)]; ok {
			legs = append(legs, string(l)+"="+id)
		}
	}
	if len(legs) > 0 {
		attrs["legs"] = strings.Join(legs, ",")
	}
	for i := range min(len(t.Manifests), maxAuditedManifests) {
		attrs["manifest."+strconv.Itoa(i)] = t.Manifests[i].ID
		attrs["envelope_digest."+strconv.Itoa(i)] = t.Manifests[i].EnvelopeDigest
	}
	if t.State != stateRunning && t.State != stateSkipped {
		maps.Copy(attrs, resultAttrs(t.Jobs))
	}
	r.audits = append(r.audits, audit.Record{
		Actor:           r.s.actor(),
		TemplateVersion: r.s.cfg.BuildVersion,
		Subject:         audit.Subject{Kind: audit.SubjectTrain, Repo: string(r.repo), ID: t.ID},
		Action:          audit.ActionStateTransition,
		Target:          t.State,
		Outcome:         "ok",
		Attrs:           attrs,
	})
}

// Limits of one record's attributes: 10 fixed, 8 for the manifests and 3 for each of 14 results, within audit.MaxAttrs.
const (
	maxAuditedResults   = 14
	maxAuditedManifests = 4
)

// resultAttrs lists the recorded results: the gate's check, the attempt and the conclusion of each, and how many were
// left out.
func resultAttrs(jobs []trainJob) map[string]string {
	attrs := map[string]string{}
	n := 0
	for i := range jobs {
		j := &jobs[i]
		if j.Recorded == nil {
			continue
		}
		if n >= maxAuditedResults {
			attrs["results_omitted"] = strconv.Itoa(recordedCount(jobs) - n)
			break
		}
		k := strconv.Itoa(n)
		attrs["gate_check."+k] = j.Gate.CheckID
		attrs["attempt."+k] = strconv.Itoa(j.Attempt)
		attrs["conclusion."+k] = string(j.Recorded.Conclusion)
		n++
	}
	return attrs
}

func recordedCount(jobs []trainJob) int {
	n := 0
	for i := range jobs {
		if jobs[i].Recorded != nil {
			n++
		}
	}
	return n
}
