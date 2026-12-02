// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"context"
)

// RevisionView is the private view of a revision returned to QE and the scenario reviewer. It holds private bytes.
type RevisionView struct {
	Revision Revision
	Status   Status
	Author   Author
	Bundle   Bundle
}

// Read returns a revision's private bundle to QE or the scenario reviewer of the suite's repo (INT-6). When the
// intent source fails it returns [ErrIntentUnavailable] with a zero view, so no private byte leaves the store and
// no ok entry is written (INT-9).
func (s *Store) Read(ctx context.Context, cred Credential, suite SuiteID, rev Revision) (RevisionView, error) { // INT-6
	const op = "read"
	w, err := s.authorize(ctx, cred, op, &suite, RoleQE, RoleScenarioReviewer)
	if err != nil {
		return RevisionView{}, err
	}
	if cerr := s.checkSuite(ctx, w, op, suite); cerr != nil {
		return RevisionView{}, cerr
	}
	var out RevisionView
	var refusal error
	rf := suiteRef(suite)
	err = s.cfg.Backend.View(ctx, suite, func(st *State, tx ReadTx) error {
		rf = rf.at(st)
		rec := st.Revisions[rev]
		if rec == nil {
			refusal = ErrNotFound
			return nil
		}
		if ierr := checkBound(suite, rec); ierr != nil {
			return ierr
		}
		in, ierr := s.currentIntent(ctx, suite)
		if ierr != nil {
			return ierr
		}
		files, ierr := loadFiles(tx, rec)
		if ierr != nil {
			return ierr
		}
		// The audit entry is committed before any private byte leaves the store.
		if ierr := s.commitAudit(ctx, w, op, rf, map[string]string{attrRevision: string(rev)}); ierr != nil {
			return ierr
		}
		status, _, _ := effective(st, rec, in)
		b := rec.Bundle.normalized()
		b.Files = files
		out = RevisionView{Revision: rec.Revision, Status: status, Author: rec.Author, Bundle: b}
		return nil
	})
	if err != nil {
		s.refused(ctx, w, op, rf, err)
		return RevisionView{}, wrapOp(op, err)
	}
	if refusal != nil {
		s.refused(ctx, w, op, rf, refusal)
		return RevisionView{}, refusal
	}
	return out, nil
}
