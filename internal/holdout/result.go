// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"time"
)

// RunResult is the public view of one run for the acceptance scheduler (PIP-3, PIP-15). It holds pins, public
// scenario IDs, symptoms and attempt timing, never a private byte.
type RunResult struct {
	Record    RunRecord // the public pins IssueGrant stored
	Suite     SuiteID
	Revision  Revision
	Scenarios []string // bound public IDs, sorted
	Attempts  []AttemptResult
	// Final says the run is decided, from persisted state only: an attempt recorded a failure, or the current attempt
	// recorded a pass and every other opened attempt has an outcome, is abandoned or was released. A fenced attempt
	// that never opened never blocks, because Open takes only the current attempt.
	Final bool
	// Passed is Final with no recorded failure.
	Passed bool
	// Settleable says an opened attempt with no outcome that is not abandoned or released is at or past its ReportBy by the store
	// clock, so [Store.SettleRun] can make a pass final.
	Settleable      bool
	FailedScenarios []string           // sorted union over every recorded failure
	Symptoms        map[string]Symptom // from the lowest-numbered failing attempt per ID; a legacy failure maps to no entry
}

// AttemptResult is the public state of one attempt.
type AttemptResult struct {
	Number     int
	Assignment string
	ExpiresAt  time.Time
	Opened     bool
	ReportBy   time.Time
	Abandoned  bool
	Recorded   bool
	Passed     bool
	// Released is why the attempt ended early without an outcome, or "" (PIP-15, P6). A released attempt blocks
	// nothing: it is never unsettled.
	Released ReleaseCause
	// ReleasedAt is the store clock when it was released.
	ReleasedAt time.Time
}

// resultOf computes a run's public result from its persisted state and the store clock.
func (s *Store) resultOf(st *State, run *RunState) RunResult {
	now := s.cfg.Clock()
	res := RunResult{Record: run.Record, Suite: run.Record.Suite, Revision: run.Record.SuiteRevision}
	if rec := st.Revisions[run.Record.SuiteRevision]; rec != nil {
		res.Scenarios = rec.Bundle.ScenarioIDs()
	}
	failed := map[string]bool{}
	anyFailure, unsettled := false, false
	for i := range run.Attempts {
		a := &run.Attempts[i]
		ar := AttemptResult{
			Number: a.Number, Assignment: a.Assignment, ExpiresAt: a.ExpiresAt, Opened: a.Opened, ReportBy: a.ReportBy,
			Abandoned: a.Abandoned, Recorded: a.Outcome != nil, Released: a.Released, ReleasedAt: a.ReleasedAt,
		}
		switch {
		case a.Outcome != nil:
			ar.Passed = a.Outcome.Passed
			if !a.Outcome.Passed {
				anyFailure = true
				res.addFailure(a.Outcome, failed)
			}
		case a.Opened && !a.Abandoned && a.Released == "":
			unsettled = true
			res.Settleable = res.Settleable || !now.Before(a.ReportBy)
		}
		res.Attempts = append(res.Attempts, ar)
	}
	res.FailedScenarios = slices.Sorted(maps.Keys(failed))
	if n := len(run.Attempts); n > 0 {
		cur := run.Attempts[n-1]
		currentPass := cur.Outcome != nil && cur.Outcome.Passed
		res.Final = anyFailure || currentPass && !unsettled
	}
	res.Passed = res.Final && !anyFailure
	return res
}

// addFailure adds a failed outcome's scenarios to failed, and each one's symptom unless a lower-numbered attempt gave
// one already.
func (r *RunResult) addFailure(o *Outcome, failed map[string]bool) {
	for _, id := range o.FailedScenarios {
		failed[id] = true
		sy, ok := o.Symptoms[id]
		if !ok {
			continue
		}
		if r.Symptoms == nil {
			r.Symptoms = map[string]Symptom{}
		}
		if _, set := r.Symptoms[id]; !set {
			r.Symptoms[id] = sy
		}
	}
}

// RunResult returns the public result of a run to the acceptance scheduler. Everyone else is denied before any
// backend read, with the bare [ErrDenied]. An unknown run and another repo's run are both [ErrNotFound].
func (s *Store) RunResult(ctx context.Context, cred Credential, runID string) (RunResult, error) { // PIP-3, PIP-15
	const op = "run-result"
	w, suite, err := s.schedulerRun(ctx, cred, op, runID)
	if err != nil {
		return RunResult{}, err
	}
	var out RunResult
	var refusal error
	rf := suiteRef(suite)
	err = s.cfg.Backend.View(ctx, suite, func(st *State, _ ReadTx) error {
		rf = rf.at(st)
		run := st.Runs[runID]
		if run == nil || run.Record.Suite != suite {
			refusal = ErrNotFound
			return nil
		}
		if ierr := s.commitAudit(ctx, w, op, rf, map[string]string{attrRunID: clean(runID)}); ierr != nil {
			return ierr
		}
		out = s.resultOf(st, run)
		return nil
	})
	if err != nil {
		s.refused(ctx, w, op, rf, err)
		return RunResult{}, wrapOp(op, err)
	}
	if refusal != nil {
		s.refused(ctx, w, op, rf, refusal)
		return RunResult{}, refusal
	}
	return out, nil
}

// SettleRun marks every opened attempt of the run that has no outcome, was not released and is at or past its report
// deadline as abandoned, so a pass can become final (PIP-3). After it, that attempt's RecordOutcome is refused whatever the
// caller's clock says. It returns the result computed after the change.
func (s *Store) SettleRun(ctx context.Context, cred Credential, runID string) (RunResult, error) { // PIP-3
	const op = "settle-run"
	w, suite, err := s.schedulerRun(ctx, cred, op, runID)
	if err != nil {
		return RunResult{}, err
	}
	var out RunResult
	err = s.run(ctx, w, op, suiteRef(suite), func(st *State, _ WriteTx, buf *auditBuf, rf ref) error {
		run := st.Runs[runID]
		if run == nil || run.Record.Suite != suite {
			return ErrNotFound
		}
		now := s.cfg.Clock()
		settled := 0
		for i := range run.Attempts {
			at := &run.Attempts[i]
			if !at.Opened || at.Outcome != nil || at.Abandoned || at.Released != "" || now.Before(at.ReportBy) {
				continue
			}
			attrs := map[string]string{
				attrRevision: string(run.Record.SuiteRevision), attrRunID: clean(runID), attrAttempt: strconv.Itoa(at.Number),
			}
			s.appendOK(buf, w, "abandoned", rf, attrs)
			at.Abandoned = true
			settled++
		}
		s.commitTx(buf, w, op, rf, map[string]string{attrRunID: clean(runID), "settled": strconv.Itoa(settled)})
		out = s.resultOf(st, run)
		return nil
	})
	if err != nil {
		return RunResult{}, err
	}
	return out, nil
}

// schedulerRun authorizes the acceptance scheduler and resolves the run's suite, before any suite is read. An
// unknown run is [ErrNotFound] and is not audited, because every new run start asks for it first. Another repo's
// run is also [ErrNotFound], audited as a denial with the install-level subject. A backend failure is returned as a
// wrapped error (not ErrDenied) and audited on the denial chain with the install-level subject.
func (s *Store) schedulerRun(ctx context.Context, cred Credential, op, runID string) (Workload, SuiteID, error) {
	w, err := s.authorize(ctx, cred, op, nil, RoleAcceptanceScheduler)
	if err != nil {
		return Workload{}, SuiteID{}, err
	}
	suite, found, err := s.cfg.Backend.SuiteOfRun(ctx, runID)
	if err != nil {
		s.deny(ctx, &w, op, ref{}, refusalCode(err))
		return Workload{}, SuiteID{}, wrapOp(op, err)
	}
	if !found {
		// A run that does not exist is the normal first look of every start: not a denial, nothing to audit.
		return Workload{}, SuiteID{}, ErrNotFound
	}
	if suite.Repo != w.Repo {
		s.deny(ctx, &w, op, ref{}, reasonUnknown)
		return Workload{}, SuiteID{}, ErrNotFound
	}
	return w, suite, nil
}
