// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"
	"strconv"
)

// domainRecord separates a fix record revision from every other SHA-256 the factory computes.
const domainRecord = "lightsout.fix.record.v1"

// lp writes s with an 8-byte big-endian length prefix, so two different field lists never share an encoding.
func lp(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	_, _ = io.WriteString(h, s)
}

func lpInt(h hash.Hash, n int64) { lp(h, strconv.FormatInt(n, 10)) }

func lpScalar(h hash.Hash, s Scalar) {
	lp(h, s.Kind)
	lp(h, s.Text)
}

// Revision is the revision of a fix record: the identity an authorization is bound to. It covers the forge, the
// issue's node ID, the sequence number of the request (which only grows), the revision of the classification and of
// the scenario QE wrote beside the record, and every field of the record in its order, so the same record on another
// issue, or on this one after an edit, has another revision. It is 64 hex digits. It is not JSON: no map or member
// order can change it.
func Revision(forgeName, node string, seq int, classificationRevision, scenarioRevision string, r *Record) string {
	h := sha256.New()
	lp(h, domainRecord)
	lp(h, forgeName)
	lp(h, node)
	lpInt(h, int64(seq))
	lp(h, classificationRevision)
	lp(h, scenarioRevision)
	lp(h, r.Report.Observed)
	lp(h, r.Report.Expected)
	lpInt(h, int64(len(r.Callers)))
	for i := range r.Callers {
		lp(h, r.Callers[i].Path)
		lp(h, r.Callers[i].Symbol)
		lp(h, r.Callers[i].Reliance)
	}
	lp(h, r.Correction)
	lp(h, r.Reproducer.Path)
	lp(h, r.Reproducer.Name)
	lp(h, r.Oracle.ProducerID)
	lp(h, string(r.Oracle.WorkflowID))
	lp(h, r.Oracle.WorkflowRevision)
	lp(h, r.Oracle.CheckID)
	lp(h, r.CaseManifest)
	lpInt(h, int64(len(r.Deltas)))
	for i := range r.Deltas {
		d := &r.Deltas[i]
		lp(h, d.Case)
		lp(h, d.Boundary)
		lp(h, d.Record)
		lp(h, d.Operation)
		lp(h, d.Field)
		lpScalar(h, d.Before)
		lpScalar(h, d.After)
	}
	return hex.EncodeToString(h.Sum(nil))
}
