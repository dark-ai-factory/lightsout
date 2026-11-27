// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	// wake asks for another re-read of the train subject when the transaction commits: a train that just began has
	// jobs to send.
	wake   bool
	audits []audit.Record
	// fence is the policy revision the transaction holds the active-policy row against, or "".
	fence string
}

// RereadTrain re-reads one repository's schedule (PIP-11). It reads the schedule and the running train, advances the
// train or decides whether a train is due and starts one, and returns the function that records the result in the
// loop's transaction.
func (s *Service) RereadTrain(ctx context.Context, repo forge.RepoID) (func(ctx context.Context, tx store.Txn) error, error) {
	r := &reread{s: s, repo: repo, now: s.now()}
	if err := s.d.Store.Tx(ctx, r.load); err != nil {
		return nil, err
	}
	if err := r.run(ctx); err != nil {
		return nil, err
	}
	return r.finish(), nil
}

func (r *reread) load(ctx context.Context, tx store.Txn) error {
	var err error
	if r.held, err = getRow(ctx, tx, scheduleRowID(r.repo)); err != nil {
		return err
	}
	if r.sched, err = r.s.decodeSchedule(r.held, r.repo); err != nil {
		return err
	}
	if r.before, err = json.Marshal(r.sched); err != nil {
		return err
	}
	if r.sched.Current == "" {
		return nil
	}
	seq, ok := seqOf(r.repo, r.sched.Current)
	if !ok {
		return fmt.Errorf("%w: the running train %q is not this repository's", ErrCorrupt, r.sched.Current)
	}
	lt, err := r.s.loadTrain(ctx, tx, r.repo, seq)
	if err != nil {
		return err
	}
	if lt.row.State != stateRunning {
		return fmt.Errorf("%w: the schedule's running train is %s", ErrCorrupt, lt.row.State)
	}
	r.cur = &lt
	r.curBefore, err = json.Marshal(lt.row)
	return err
}

func (r *reread) run(ctx context.Context) error {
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
		if err := r.s.page(ctx, Page{Key: key, Repo: r.repo, Reason: ReasonPendingFull}); err != nil {
			return err
		}
	}
	var err error
	if r.cur != nil {
		err = r.advance(ctx)
	} else {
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

// page asks the owner's attention, once per key. Without a pager nothing is sent.
func (s *Service) page(ctx context.Context, p Page) error {
	if s.d.Pager == nil {
		return nil
	}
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
		if perr := r.putFinishRows(ctx, tx); perr != nil {
			return perr
		}
		r.sched.normalize()
		if now, merr := json.Marshal(r.sched); merr == nil && !bytes.Equal(now, r.before) {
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
	if r.cur != nil {
		cur, gerr := getRow(ctx, tx, trainRowID(r.repo, r.cur.row.Seq))
		if gerr != nil {
			return heldRow{}, gerr
		}
		if cur.version() != r.cur.held.version() {
			return heldRow{}, fmt.Errorf("%w: the train moved since it was read", store.ErrConflict)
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
		if now, err := json.Marshal(r.cur.row); err == nil && !bytes.Equal(now, r.curBefore) {
			return putRow(ctx, tx, trainRowID(r.repo, r.cur.row.Seq), r.repo, r.cur.row, r.cur.held)
		}
	}
	return nil
}

// putFinishRows puts the durable rows of the train the re-read finished: the exact manifest of a qualified train, once,
// and each feature's latest train.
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
