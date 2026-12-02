// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
)

// Propose stores b as a new proposed revision and returns its address. Only QE of b's suite may call it. The
// author is the verified workload, never a field of b.
//
// b.Parent must be the suite's current head (compare-and-swap), so concurrent proposals cannot fork the suite; a
// head still awaiting review also blocks. If the head recorded a failure, only a Correction that replaces it and
// cites a failed run recorded for the same suite and revision is accepted; a plain successor gets [ErrFrozen]
// (INT-9, PIP-15). Either way the revision needs its own independent review before any run uses it.
//
// The suite's revision limit starts at [BaseRevisionLimit] and an installation admin raises it, at most to
// [MaxRevisions] (PIP-15). The limit is read, without a lock, only once the suite holds [BaseRevisionLimit]
// revisions; a failed read, or a value outside [BaseRevisionLimit, MaxRevisions], fails closed as an error that is
// not [ErrLimit], storing nothing.
//
// It resolves the suite's issue node through [Config.Issues] after authorization and before any backend read, with
// no cache. The resolved node is never used to audit a refusal before the transaction has compared it with the bound
// one: those refusals, and a backend failure before the transaction body runs, use the install form with the suite
// attribute. An issue that cannot be resolved, or whose node differs from the one bound to the suite, is
// [ErrIssueUnavailable] (audited as reason "issue-unavailable"). The first Propose that stores a revision binds the
// node to the suite (NFR-4, AGT-6).
//
// It refuses, before any backend read, a bundle whose metadata is over [MaxMetadataBytes] or that binds a layer with
// no cap or more scenarios than its cap in [Config.LayerCaps] ([ErrInvalid]). It refuses a suite that already holds
// its current limit of revisions with [ErrLimit] (audited as reason "limit"), storing nothing (INT-6, SEC-1, PIP-15).
func (s *Store) Propose(ctx context.Context, cred Credential, b Bundle) (Revision, error) { // INT-6, INT-7, INT-9
	const op = "propose"
	w, err := s.authorize(ctx, cred, op, &b.Suite, RoleQE)
	if err != nil {
		return "", err
	}
	if cerr := s.checkSuite(ctx, w, op, b.Suite); cerr != nil {
		return "", cerr
	}
	node, err := s.resolve(ctx, w, op, b.Suite)
	if err != nil {
		return "", err
	}
	// The resolved node stays a local value: the ref used for auditing gets a node only from stored state, or inside
	// the transaction once the binding is checked (NFR-4, AGT-6).
	rf := suiteRef(b.Suite)
	n := b.normalized()
	if ierr := n.validate(); ierr != nil {
		s.refused(ctx, w, op, rf, ierr)
		return "", ierr
	}
	if ierr := s.cfg.LayerCaps.check(n); ierr != nil {
		s.refused(ctx, w, op, rf, ierr)
		return "", ierr
	}
	rev := n.Revision()
	err = s.run(ctx, w, op, rf, func(st *State, tx WriteTx, buf *auditBuf, rf ref) error {
		// The forge answered differently from the node bound at the first Propose: fail closed, audited under the
		// bound node. The suite keeps the node it was first bound to (NFR-4).
		if st.IssueNode != "" && st.IssueNode != node {
			return ErrIssueUnavailable
		}
		limit, lerr := s.revisionLimit(ctx, n.Suite, len(st.Revisions))
		if lerr != nil {
			return abort(lerr) // a failed or absurd limit read is an error, not ErrLimit: nothing is stored or audited ok
		}
		if refusal := proposeChecks(st, n, rev, limit); refusal != nil {
			return refusal
		}
		// The blobs go first; the "ok" entry is buffered and flushed only when the transaction is about to commit.
		if ierr := tx.PutFiles(rev, n.Files); ierr != nil {
			return abort(ierr)
		}
		attrs := map[string]string{attrRevision: string(rev), "parent": string(n.Parent)}
		if st.IssueNode == "" {
			rf.node = node // this Propose binds the node, so its success entry names it
		}
		s.commitTx(buf, w, op, rf, attrs)
		meta := fileMetas(n.Files)
		n.Files = nil // the bytes live in the blob store
		st.Revisions[rev] = &RevisionRecord{
			Revision: rev, Bundle: n, Files: meta, Status: StatusProposed, Author: w.author(), ProposedAt: s.cfg.Clock(),
		}
		st.Head = rev
		st.IssueNode = node // write-once: bound by the first Propose that stores a revision
		return nil
	})
	if err != nil {
		return "", err
	}
	return rev, nil
}

// resolve asks the forge for the suite's issue node. Only Propose calls it, after authorization and before any
// backend work, and nothing is cached: every other path reads the node bound in the suite's state, so a forge outage
// cannot stop a fenced failure from landing and an audit label never changes an acceptance decision. The node is
// untrusted forge text, so it must be storable and auditable (SEC-1). A failure is audited with no node.
func (s *Store) resolve(ctx context.Context, w Workload, op string, suite SuiteID) (string, error) {
	node, ok, err := s.cfg.Issues.IssueNode(ctx, suite)
	if err == nil && ok && node != "" && validText(node, maxFieldBytes) {
		return node, nil
	}
	reason := ErrIssueUnavailable
	if err != nil {
		reason = fmt.Errorf("%w: %w", ErrIssueUnavailable, err)
	}
	s.refused(ctx, w, op, suiteRef(suite), reason)
	return "", reason
}

func proposeChecks(st *State, n Bundle, rev Revision, limit int) error {
	if len(st.Revisions) >= limit {
		return ErrLimit
	}
	if _, dup := st.Revisions[rev]; dup || n.Parent != st.Head {
		return ErrConflict
	}
	if n.Parent == "" {
		if n.Correction != nil {
			return ErrBadCorrection
		}
		return nil
	}
	parent := st.Revisions[n.Parent]
	if parent == nil { // a head that names no revision means a corrupt backend: fail closed
		return ErrConflict
	}
	if parent.Status == StatusProposed {
		return ErrState
	}
	return freezeGate(st, parent, n)
}

// frozen reports whether a failure was recorded against rec. It is derived from the recorded outcomes, so a
// frozen revision stays frozen even after its status changes to stale.
func frozen(st *State, rec *RevisionRecord) bool {
	if rec.Status == StatusFrozen {
		return true
	}
	for _, r := range st.Runs {
		if r.Record.SuiteRevision == rec.Revision && runFailed(r) {
			return true
		}
	}
	return false
}

func runFailed(r *RunState) bool {
	return slices.ContainsFunc(r.Attempts, func(a AttemptState) bool { return a.Outcome != nil && !a.Outcome.Passed })
}

// failedRunRecorded reports whether c cites a run of this suite and replaced revision with a recorded failure.
func failedRunRecorded(st *State, suite SuiteID, c *Correction) bool {
	r, ok := st.Runs[c.FailedRun]
	return ok && r.Record.Suite == suite && r.Record.SuiteRevision == c.Replaces && runFailed(r)
}

// fileMetas returns the metadata of files, which must be sorted by path.
func fileMetas(files []File) []FileMeta {
	out := make([]FileMeta, len(files))
	for i, f := range files {
		sum := sha256.Sum256(f.Bytes)
		out[i] = FileMeta{Path: f.Path, Mode: f.Mode, Kind: f.Kind, Size: len(f.Bytes), SHA256: hex.EncodeToString(sum[:])}
	}
	return out
}

// loadFiles returns the files of rec. Each File is built from the recorded metadata (path, mode, kind) plus the
// blob bytes, which must match the recorded size and SHA-256. The content address of the whole bundle is then
// recomputed and compared with the revision ID, so tampering with the metadata and the blob together is caught too.
// Any mismatch, including a different blob count, releases nothing.
func loadFiles(tx ReadTx, rec *RevisionRecord) ([]File, error) {
	blobs, ok := tx.Files(rec.Revision)
	if !ok || len(blobs) != len(rec.Files) {
		return nil, errors.New("holdout: stored files are missing")
	}
	out := make([]File, len(blobs))
	for i, m := range rec.Files {
		sum := sha256.Sum256(blobs[i].Bytes)
		if len(blobs[i].Bytes) != m.Size || hex.EncodeToString(sum[:]) != m.SHA256 {
			return nil, errors.New("holdout: stored files fail their digest")
		}
		out[i] = File{Path: m.Path, Mode: m.Mode, Kind: m.Kind, Bytes: bytes.Clone(blobs[i].Bytes)}
	}
	b := rec.Bundle.normalized()
	b.Files = out
	if b.Revision() != rec.Revision {
		return nil, errors.New("holdout: stored revision fails its content address")
	}
	return out, nil
}
