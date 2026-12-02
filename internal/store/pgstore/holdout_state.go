// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package pgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
)

// dtoVersion is the "v" field of the JSON the holdout tables keep. A reader refuses any other value and any unknown
// field, so a stored record that this binary does not understand fails closed instead of loading partly.
const dtoVersion = 1

// The DTOs are private to this file: the domain types carry no JSON tags, so renaming a domain field can never
// change what is stored.
type bundleDTO struct {
	V          int            `json:"v"`
	Repo       string         `json:"repo"`
	Issue      int            `json:"issue"`
	Parent     string         `json:"parent"`
	Intent     string         `json:"intent_revision"`
	Scenarios  []bindingDTO   `json:"scenarios"`
	Correction *correctionDTO `json:"correction"`
}

type bindingDTO struct {
	ScenarioID string   `json:"scenario_id"`
	Layer      string   `json:"layer"`
	Entry      string   `json:"entry"`
	Private    []string `json:"private"`
}

type correctionDTO struct {
	Replaces  string `json:"replaces"`
	FailedRun string `json:"failed_run"`
	Reason    string `json:"reason"`
}

type filesDTO struct {
	V     int           `json:"v"`
	Files []fileMetaDTO `json:"files"`
}

type fileMetaDTO struct {
	Path   string `json:"path"`
	Mode   uint32 `json:"mode"`
	Kind   string `json:"kind"`
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

// normalizedBundle returns b with scenarios and files sorted, as State.Clone keeps them. The domain's own
// normalization is unexported, and Clone applies it to every revision record, so a throwaway state reaches it.
func normalizedBundle(b holdout.Bundle) holdout.Bundle {
	s := holdout.State{Revisions: map[holdout.Revision]*holdout.RevisionRecord{"": {Bundle: b}}}
	return s.Clone().Revisions[""].Bundle
}

func encodeBundle(b holdout.Bundle) ([]byte, error) {
	n := normalizedBundle(b)
	dto := bundleDTO{
		V: dtoVersion, Repo: string(n.Suite.Repo), Issue: n.Suite.Issue, Parent: string(n.Parent),
		Intent: n.IntentRevision, Scenarios: make([]bindingDTO, len(n.Scenarios)),
	}
	for i, s := range n.Scenarios {
		dto.Scenarios[i] = bindingDTO{ScenarioID: s.ScenarioID, Layer: s.Layer, Entry: s.Entry, Private: s.Private}
	}
	if c := n.Correction; c != nil {
		dto.Correction = &correctionDTO{Replaces: string(c.Replaces), FailedRun: c.FailedRun, Reason: c.Reason}
	}
	data, err := json.Marshal(dto)
	if err != nil {
		return nil, fmt.Errorf("%w: encode bundle", holdout.ErrInvalid)
	}
	// json.Marshal replaces invalid UTF-8 with U+FFFD instead of failing, so decode and compare: nothing is stored
	// that does not read back as the same bundle.
	back, err := decodeBundle(data)
	if err != nil || !reflect.DeepEqual(canonicalBundle(back), canonicalBundle(n)) {
		return nil, fmt.Errorf("%w: bundle does not survive storage", holdout.ErrInvalid)
	}
	return data, nil
}

func decodeBundle(data []byte) (holdout.Bundle, error) {
	var dto bundleDTO
	if err := strictJSON(data, &dto); err != nil || dto.V != dtoVersion {
		return holdout.Bundle{}, errors.New("holdout: stored bundle is malformed")
	}
	b := holdout.Bundle{
		Suite:  holdout.SuiteID{Repo: forgeRepo(dto.Repo), Issue: dto.Issue},
		Parent: holdout.Revision(dto.Parent), IntentRevision: dto.Intent,
		Scenarios: make([]holdout.Binding, len(dto.Scenarios)),
	}
	for i, s := range dto.Scenarios {
		b.Scenarios[i] = holdout.Binding{ScenarioID: s.ScenarioID, Layer: s.Layer, Entry: s.Entry, Private: s.Private}
	}
	if c := dto.Correction; c != nil {
		b.Correction = &holdout.Correction{Replaces: holdout.Revision(c.Replaces), FailedRun: c.FailedRun, Reason: c.Reason}
	}
	return b, nil
}

func encodeFiles(files []holdout.FileMeta) ([]byte, error) {
	dto := filesDTO{V: dtoVersion, Files: make([]fileMetaDTO, len(files))}
	for i, f := range files {
		dto.Files[i] = fileMetaDTO{Path: f.Path, Mode: f.Mode, Kind: string(f.Kind), Size: f.Size, SHA256: f.SHA256}
	}
	data, err := json.Marshal(dto)
	if err != nil {
		return nil, fmt.Errorf("%w: encode files", holdout.ErrInvalid)
	}
	back, err := decodeFiles(data)
	if err != nil || !reflect.DeepEqual(canonicalFiles(back), canonicalFiles(files)) {
		return nil, fmt.Errorf("%w: file list does not survive storage", holdout.ErrInvalid)
	}
	return data, nil
}

func decodeFiles(data []byte) ([]holdout.FileMeta, error) {
	var dto filesDTO
	if err := strictJSON(data, &dto); err != nil || dto.V != dtoVersion {
		return nil, errors.New("holdout: stored file list is malformed")
	}
	out := make([]holdout.FileMeta, len(dto.Files))
	for i, f := range dto.Files {
		out[i] = holdout.FileMeta{Path: f.Path, Mode: f.Mode, Kind: holdout.FileKind(f.Kind), Size: f.Size, SHA256: f.SHA256}
	}
	return out, nil
}

func strictJSON(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// holdoutVerify compares the state read back after the writes with the state the function asked for. Any
// difference is an error that names no value: the stored state must be exactly what was requested.
func holdoutVerify(want, got *holdout.State) error {
	if !reflect.DeepEqual(canonicalState(want), canonicalState(got)) {
		return fmt.Errorf("%w: the stored state differs from the requested state", holdout.ErrInvalid)
	}
	return nil
}

// loadHoldout reads one suite's whole state through q. A suite with no row is the empty state. Maps are never nil.
func loadHoldout(ctx context.Context, q queryer, suite holdout.SuiteID) (holdout.State, error) {
	st := holdout.State{
		Revisions: map[holdout.Revision]*holdout.RevisionRecord{},
		Runs:      map[string]*holdout.RunState{},
		Disclosed: map[string]bool{},
	}
	repo, issue := string(suite.Repo), suite.Issue
	var head, issueNode string
	var lastReject []string
	err := q.QueryRow(ctx, `SELECT head, last_reject, issue_node FROM holdout_suites WHERE repo = $1 AND issue = $2`, repo, issue).Scan(&head, &lastReject, &issueNode)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return st, nil
	case err != nil:
		return holdout.State{}, holdoutErr("holdout load suite", err)
	}
	st.Head, st.LastReject, st.IssueNode = holdout.Revision(head), lastReject, issueNode
	steps := []func() error{
		func() error { return loadRevisions(ctx, q, &st, repo, issue) },
		func() error { return loadReviews(ctx, q, &st, repo, issue) },
		func() error { return loadAttestations(ctx, q, &st, repo, issue) },
		func() error { return loadDisclosures(ctx, q, &st, repo, issue) },
		func() error { return loadRuns(ctx, q, &st, repo, issue) },
		func() error { return loadAttempts(ctx, q, &st, repo, issue) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return holdout.State{}, err
		}
	}
	return st, nil
}

// readTime maps a stored time to the domain: UTC, and NULL is the zero time.
func readTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

func loadRevisions(ctx context.Context, q queryer, st *holdout.State, repo string, issue int) error {
	rows, err := q.Query(ctx, `
SELECT r.revision, r.bundle, r.files, r.author_principal, r.author_session, r.proposed_at, s.status
FROM holdout_revisions r LEFT JOIN holdout_revision_status s USING (repo, issue, revision)
WHERE r.repo = $1 AND r.issue = $2 LIMIT $3`, repo, issue, holdout.MaxRevisions+1)
	if err != nil {
		return holdoutErr("holdout load revisions", err)
	}
	defer rows.Close()
	for rows.Next() {
		if len(st.Revisions) >= holdout.MaxRevisions { // INT-6, SEC-1: one row past the cap is enough to refuse
			return errors.New("holdout: suite holds too many revisions")
		}
		var rev string
		var bundle, files []byte
		var rec holdout.RevisionRecord
		var proposed time.Time
		var status *string
		if err = rows.Scan(&rev, &bundle, &files, &rec.Author.Principal, &rec.Author.Session, &proposed, &status); err != nil {
			return holdoutErr("holdout scan revision", err)
		}
		if status == nil {
			return errors.New("holdout: stored revision has no status")
		}
		rec.Revision, rec.Status, rec.ProposedAt = holdout.Revision(rev), holdout.Status(*status), proposed.UTC()
		if rec.Bundle, err = decodeBundle(bundle); err != nil {
			return err
		}
		if rec.Files, err = decodeFiles(files); err != nil {
			return err
		}
		st.Revisions[rec.Revision] = &rec
	}
	return holdoutErr("holdout load revisions", rows.Err())
}

func loadReviews(ctx context.Context, q queryer, st *holdout.State, repo string, issue int) error {
	rows, err := q.Query(ctx, `
SELECT revision, reviewer_principal, reviewer_session, verdict, intent_revision, mismatched, reason, at
FROM holdout_reviews WHERE repo = $1 AND issue = $2`, repo, issue)
	if err != nil {
		return holdoutErr("holdout load reviews", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rev, verdict string
		var rv holdout.ReviewRecord
		if err = rows.Scan(&rev, &rv.Reviewer.Principal, &rv.Reviewer.Session, &verdict, &rv.IntentRevision, &rv.Mismatched, &rv.Reason, &rv.At); err != nil {
			return holdoutErr("holdout scan review", err)
		}
		rec := st.Revisions[holdout.Revision(rev)]
		if rec == nil {
			return errors.New("holdout: stored review has no revision")
		}
		rv.Verdict, rv.At = holdout.Verdict(verdict), rv.At.UTC()
		rec.Review = &rv
	}
	return holdoutErr("holdout load reviews", rows.Err())
}

// loadAttestations reads the latest attestation of each revision: the highest seq wins.
func loadAttestations(ctx context.Context, q queryer, st *holdout.State, repo string, issue int) error {
	rows, err := q.Query(ctx, `
SELECT DISTINCT ON (revision) revision, reviewer_principal, reviewer_session, disclosed, at
FROM holdout_attestations WHERE repo = $1 AND issue = $2 ORDER BY revision, seq DESC`, repo, issue)
	if err != nil {
		return holdoutErr("holdout load attestations", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rev string
		var disclosed []string
		var at holdout.Attestation
		if err = rows.Scan(&rev, &at.Reviewer.Principal, &at.Reviewer.Session, &disclosed, &at.At); err != nil {
			return holdoutErr("holdout scan attestation", err)
		}
		rec := st.Revisions[holdout.Revision(rev)]
		if rec == nil {
			return errors.New("holdout: stored attestation has no revision")
		}
		at.At, at.Disclosed = at.At.UTC(), make(map[string]bool, len(disclosed))
		for _, id := range disclosed {
			at.Disclosed[id] = true
		}
		rec.Attestation = &at
	}
	return holdoutErr("holdout load attestations", rows.Err())
}

func loadDisclosures(ctx context.Context, q queryer, st *holdout.State, repo string, issue int) error {
	rows, err := q.Query(ctx, `SELECT case_id FROM holdout_disclosures WHERE repo = $1 AND issue = $2`, repo, issue)
	if err != nil {
		return holdoutErr("holdout load disclosures", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return holdoutErr("holdout scan disclosure", err)
		}
		st.Disclosed[id] = true
	}
	return holdoutErr("holdout load disclosures", rows.Err())
}

func loadRuns(ctx context.Context, q queryer, st *holdout.State, repo string, issue int) error {
	rows, err := q.Query(ctx, `
SELECT run_id, rec_run_id, rec_repo, rec_issue, suite_revision, intent_revision, candidate_sha, artifact_digest,
       switch_config_digest, switch_key, switch_config, assignment
FROM holdout_runs WHERE repo = $1 AND issue = $2`, repo, issue)
	if err != nil {
		return holdoutErr("holdout load runs", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, recRepo, rev string
		var r holdout.RunState
		rr := &r.Record
		if err = rows.Scan(&id, &rr.RunID, &recRepo, &rr.Suite.Issue, &rev, &rr.IntentRevision, &rr.CandidateSHA,
			&rr.ArtifactDigest, &rr.SwitchConfigDigest, &rr.SwitchKey, &rr.SwitchConfig, &rr.Assignment); err != nil {
			return holdoutErr("holdout scan run", err)
		}
		rr.Suite.Repo, rr.SuiteRevision = forgeRepo(recRepo), holdout.Revision(rev)
		st.Runs[id] = &r
	}
	return holdoutErr("holdout load runs", rows.Err())
}

func loadAttempts(ctx context.Context, q queryer, st *holdout.State, repo string, issue int) error {
	rows, err := q.Query(ctx, `
SELECT a.run_id, a.number, a.assignment, a.expires_at,
       d.run_id IS NOT NULL, d.session, d.report_by,
       b.run_id IS NOT NULL,
       o.run_id IS NOT NULL, o.passed, o.failed_scenarios,
       l.cause, l.released_at
FROM holdout_attempts a
JOIN holdout_runs r ON r.run_id = a.run_id
LEFT JOIN holdout_redemptions d ON d.run_id = a.run_id AND d.number = a.number
LEFT JOIN holdout_abandonments b ON b.run_id = a.run_id AND b.number = a.number
LEFT JOIN holdout_outcomes o ON o.run_id = a.run_id AND o.number = a.number
LEFT JOIN holdout_releases l ON l.run_id = a.run_id AND l.number = a.number
WHERE r.repo = $1 AND r.issue = $2
ORDER BY a.run_id, a.number`, repo, issue)
	if err != nil {
		return holdoutErr("holdout load attempts", err)
	}
	defer rows.Close()
	for rows.Next() {
		var runID string
		var at holdout.AttemptState
		var session *string
		var reportBy *time.Time
		var hasOutcome bool
		var passed *bool
		var failed []string
		var cause *string
		var releasedAt *time.Time
		if err = rows.Scan(&runID, &at.Number, &at.Assignment, &at.ExpiresAt, &at.Opened, &session, &reportBy,
			&at.Abandoned, &hasOutcome, &passed, &failed, &cause, &releasedAt); err != nil {
			return holdoutErr("holdout scan attempt", err)
		}
		run := st.Runs[runID]
		if run == nil {
			return errors.New("holdout: stored attempt has no run")
		}
		at.ExpiresAt, at.ReportBy = at.ExpiresAt.UTC(), readTime(reportBy)
		if session != nil {
			at.Session = *session
		}
		if cause != nil {
			at.Released, at.ReleasedAt = holdout.ReleaseCause(*cause), readTime(releasedAt)
		}
		if hasOutcome {
			at.Outcome = &holdout.Outcome{Passed: passed != nil && *passed, FailedScenarios: failed}
		}
		run.Attempts = append(run.Attempts, at)
	}
	if err := holdoutErr("holdout load attempts", rows.Err()); err != nil {
		return err
	}
	rows.Close()
	return loadSymptoms(ctx, q, st, repo, issue)
}

// loadSymptoms reads the public failure symptoms (migration 0012) into the outcomes loadAttempts built. An outcome
// with no rows keeps an empty map: that is the legacy shape.
func loadSymptoms(ctx context.Context, q queryer, st *holdout.State, repo string, issue int) error {
	rows, err := q.Query(ctx, `
SELECT y.run_id, y.number, y.scenario_id, y.symptom
FROM holdout_outcome_symptoms y
JOIN holdout_runs r ON r.run_id = y.run_id
WHERE r.repo = $1 AND r.issue = $2`, repo, issue)
	if err != nil {
		return holdoutErr("holdout load symptoms", err)
	}
	defer rows.Close()
	for rows.Next() {
		var runID, scenario, symptom string
		var number int
		if err = rows.Scan(&runID, &number, &scenario, &symptom); err != nil {
			return holdoutErr("holdout scan symptom", err)
		}
		run := st.Runs[runID]
		if run == nil {
			return errors.New("holdout: stored symptom has no outcome")
		}
		idx := slices.IndexFunc(run.Attempts, func(a holdout.AttemptState) bool { return a.Number == number })
		if idx < 0 || run.Attempts[idx].Outcome == nil {
			return errors.New("holdout: stored symptom has no outcome")
		}
		o := run.Attempts[idx].Outcome
		if o.Symptoms == nil {
			o.Symptoms = map[string]holdout.Symptom{}
		}
		o.Symptoms[scenario] = holdout.Symptom(symptom)
	}
	return holdoutErr("holdout load symptoms", rows.Err())
}

// nonNil makes a slice safe to bind to a NOT NULL array column.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func sameAttestation(a, b *holdout.Attestation) bool {
	return a.Reviewer == b.Reviewer && a.At.Equal(b.At) && maps.Equal(a.Disclosed, b.Disclosed)
}

// writeHoldoutDiff writes what changed between before and st in foreign-key order and returns how many statements it ran. The two have passed
// CheckStorable and CheckAppendOnly, so every change is an insert, a status change, or a head, last_reject or issue node change.
func writeHoldoutDiff(ctx context.Context, q queryer, suite holdout.SuiteID, before, st *holdout.State) (int, error) {
	w := diffWriter{q: q, repo: string(suite.Repo), issue: suite.Issue}
	if st.Head != before.Head || !slices.Equal(st.LastReject, before.LastReject) || st.IssueNode != before.IssueNode {
		w.exec(ctx, `UPDATE holdout_suites SET head = $3, last_reject = $4, issue_node = $5 WHERE repo = $1 AND issue = $2`,
			string(st.Head), nonNil(slices.Clone(st.LastReject)), st.IssueNode)
	}
	for _, rev := range slices.Sorted(maps.Keys(st.Revisions)) {
		w.revision(ctx, rev, before.Revisions[rev], st.Revisions[rev])
	}
	for _, id := range slices.Sorted(maps.Keys(st.Disclosed)) {
		if !before.Disclosed[id] {
			w.exec(ctx, `INSERT INTO holdout_disclosures (repo, issue, case_id) VALUES ($1, $2, $3)`, id)
		}
	}
	w.runs(ctx, before, st)
	return w.n, w.err
}

// diffWriter runs statements bound to a suite and keeps the first error.
type diffWriter struct {
	q     queryer
	repo  string
	issue int
	n     int // statements executed
	err   error
}

// exec runs a statement whose first two arguments are the suite's repo and issue.
func (w *diffWriter) exec(ctx context.Context, sql string, args ...any) {
	if w.err != nil {
		return
	}
	if _, err := w.q.Exec(ctx, sql, append([]any{w.repo, w.issue}, args...)...); err != nil {
		w.err = holdoutErr("holdout write", err)
		return
	}
	w.n++
}

// execRaw runs a statement with exactly the arguments given.
func (w *diffWriter) execRaw(ctx context.Context, sql string, args ...any) {
	if w.err != nil {
		return
	}
	if _, err := w.q.Exec(ctx, sql, args...); err != nil {
		w.err = holdoutErr("holdout write", err)
		return
	}
	w.n++
}

// revision writes a new revision's rows, then a new review and attestation, and only then the status change of an
// existing revision: the status trigger (migration 0017) lets a revision leave proposed only when its review row
// already exists, so "review and activate" in one write needs the review first.
func (w *diffWriter) revision(ctx context.Context, rev holdout.Revision, old, cur *holdout.RevisionRecord) {
	if w.err != nil {
		return
	}
	if old == nil {
		bundle, err := encodeBundle(cur.Bundle)
		if err != nil {
			w.err = err
			return
		}
		files, err := encodeFiles(cur.Files)
		if err != nil {
			w.err = err
			return
		}
		w.exec(ctx, `INSERT INTO holdout_revisions (repo, issue, revision, bundle, files, author_principal, author_session, proposed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			string(rev), bundle, files, cur.Author.Principal, cur.Author.Session, cur.ProposedAt.UTC())
		w.exec(ctx, `INSERT INTO holdout_revision_status (repo, issue, revision, status) VALUES ($1, $2, $3, $4)`, string(rev), string(cur.Status))
	}
	if rv := cur.Review; rv != nil && (old == nil || old.Review == nil) {
		w.exec(ctx, `INSERT INTO holdout_reviews (repo, issue, revision, reviewer_principal, reviewer_session, verdict, intent_revision, mismatched, reason, at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			string(rev), rv.Reviewer.Principal, rv.Reviewer.Session, string(rv.Verdict), rv.IntentRevision, nonNil(slices.Clone(rv.Mismatched)), rv.Reason, rv.At.UTC())
	}
	if at := cur.Attestation; at != nil && (old == nil || old.Attestation == nil || !sameAttestation(old.Attestation, at)) {
		w.exec(ctx, `INSERT INTO holdout_attestations (repo, issue, revision, seq, reviewer_principal, reviewer_session, disclosed, at)
SELECT $1, $2, $3, COALESCE(MAX(seq), 0) + 1, $4::text, $5::text, $6::text[], $7::timestamptz FROM holdout_attestations WHERE repo = $1 AND issue = $2 AND revision = $3`,
			string(rev), at.Reviewer.Principal, at.Reviewer.Session, nonNil(slices.Sorted(maps.Keys(at.Disclosed))), at.At.UTC())
	}
	if old != nil && old.Status != cur.Status {
		w.exec(ctx, `UPDATE holdout_revision_status SET status = $4 WHERE repo = $1 AND issue = $2 AND revision = $3`, string(rev), string(cur.Status))
	}
}

// runs writes new runs, then their new attempts, then the redemptions, abandonments, outcomes and releases that appeared, so
// each table's foreign key finds its parent.
func (w *diffWriter) runs(ctx context.Context, before, st *holdout.State) {
	ids := slices.Sorted(maps.Keys(st.Runs))
	for _, id := range ids {
		if _, ok := before.Runs[id]; ok {
			continue
		}
		rr := st.Runs[id].Record
		w.exec(ctx, `INSERT INTO holdout_runs (repo, issue, run_id, rec_run_id, rec_repo, rec_issue, suite_revision, intent_revision,
  candidate_sha, artifact_digest, switch_config_digest, switch_key, switch_config, assignment)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			id, rr.RunID, string(rr.Suite.Repo), rr.Suite.Issue, string(rr.SuiteRevision), rr.IntentRevision, rr.CandidateSHA,
			rr.ArtifactDigest, rr.SwitchConfigDigest, rr.SwitchKey, rr.SwitchConfig, rr.Assignment)
	}
	old := func(id string, i int) *holdout.AttemptState {
		if r := before.Runs[id]; r != nil && i < len(r.Attempts) {
			return &r.Attempts[i]
		}
		return nil
	}
	type step struct {
		sql  string
		want func(cur, old *holdout.AttemptState) bool
		args func(id string, cur *holdout.AttemptState) []any
	}
	steps := []step{
		{
			`INSERT INTO holdout_attempts (run_id, number, assignment, expires_at) VALUES ($1, $2, $3, $4)`,
			func(_, old *holdout.AttemptState) bool { return old == nil },
			func(id string, a *holdout.AttemptState) []any {
				return []any{id, a.Number, a.Assignment, a.ExpiresAt.UTC()}
			},
		},
		{
			`INSERT INTO holdout_redemptions (run_id, number, session, report_by) VALUES ($1, $2, $3, $4)`,
			func(cur, old *holdout.AttemptState) bool { return cur.Opened && (old == nil || !old.Opened) },
			func(id string, a *holdout.AttemptState) []any {
				return []any{id, a.Number, a.Session, nullTime(a.ReportBy)}
			},
		},
		{
			`INSERT INTO holdout_abandonments (run_id, number) VALUES ($1, $2)`,
			func(cur, old *holdout.AttemptState) bool { return cur.Abandoned && (old == nil || !old.Abandoned) },
			func(id string, a *holdout.AttemptState) []any { return []any{id, a.Number} },
		},
		{
			`INSERT INTO holdout_outcomes (run_id, number, passed, failed_scenarios) VALUES ($1, $2, $3, $4)`,
			func(cur, old *holdout.AttemptState) bool {
				return cur.Outcome != nil && (old == nil || old.Outcome == nil)
			},
			func(id string, a *holdout.AttemptState) []any {
				return []any{id, a.Number, a.Outcome.Passed, nonNil(slices.Clone(a.Outcome.FailedScenarios))}
			},
		},
		{
			`INSERT INTO holdout_releases (run_id, number, cause, released_at) VALUES ($1, $2, $3, $4)`,
			func(cur, old *holdout.AttemptState) bool {
				return cur.Released != "" && (old == nil || old.Released == "")
			},
			func(id string, a *holdout.AttemptState) []any {
				return []any{id, a.Number, string(a.Released), a.ReleasedAt.UTC()}
			},
		},
	}
	for _, s := range steps {
		for _, id := range ids {
			for i := range st.Runs[id].Attempts {
				cur := &st.Runs[id].Attempts[i]
				if s.want(cur, old(id, i)) {
					w.execRaw(ctx, s.sql, s.args(id, cur)...)
				}
			}
		}
	}
	w.symptoms(ctx, ids, before, st)
}

// symptoms writes the public symptoms of the outcomes that appeared, after the outcomes themselves, in the same write
// step (migration 0012).
func (w *diffWriter) symptoms(ctx context.Context, ids []string, before, st *holdout.State) {
	for _, id := range ids {
		for i := range st.Runs[id].Attempts {
			cur := &st.Runs[id].Attempts[i]
			if cur.Outcome == nil || appearedBefore(before, id, i) {
				continue
			}
			for _, sc := range slices.Sorted(maps.Keys(cur.Outcome.Symptoms)) {
				w.execRaw(ctx, `INSERT INTO holdout_outcome_symptoms (run_id, number, scenario_id, symptom) VALUES ($1, $2, $3, $4)`,
					id, cur.Number, sc, string(cur.Outcome.Symptoms[sc]))
			}
		}
	}
}

// appearedBefore says the attempt already had an outcome in before.
func appearedBefore(before *holdout.State, id string, i int) bool {
	r := before.Runs[id]
	return r != nil && i < len(r.Attempts) && r.Attempts[i].Outcome != nil
}

func forgeRepo(s string) forge.RepoID { return forge.RepoID(s) }

// canonicalState returns s in the form the comparison uses: normalized by Clone, with every empty slice and map nil
// and every time in UTC, so nil and empty are the same and times compare by instant. reflect.DeepEqual compares
// every field, so a field storage drops is still a difference. A field this function does not canonicalize can only
// cause a false difference, which fails closed as [holdout.ErrInvalid].
func canonicalState(s *holdout.State) holdout.State {
	c := s.Clone()
	for _, r := range c.Revisions {
		r.Bundle = canonicalBundle(r.Bundle)
		r.Files = canonicalFiles(r.Files)
		r.ProposedAt = r.ProposedAt.UTC()
		if r.Review != nil {
			if len(r.Review.Mismatched) == 0 {
				r.Review.Mismatched = nil
			}
			r.Review.At = r.Review.At.UTC()
		}
		if r.Attestation != nil {
			if len(r.Attestation.Disclosed) == 0 {
				r.Attestation.Disclosed = nil
			}
			r.Attestation.At = r.Attestation.At.UTC()
		}
	}
	for _, r := range c.Runs {
		if len(r.Attempts) == 0 {
			r.Attempts = nil
		}
		for i := range r.Attempts {
			a := &r.Attempts[i]
			a.ExpiresAt = a.ExpiresAt.UTC()
			a.ReportBy = a.ReportBy.UTC()
			a.ReleasedAt = a.ReleasedAt.UTC()
			if a.Outcome != nil && len(a.Outcome.FailedScenarios) == 0 {
				a.Outcome.FailedScenarios = nil
			}
			if a.Outcome != nil && len(a.Outcome.Symptoms) == 0 {
				a.Outcome.Symptoms = nil
			}
		}
	}
	if len(c.Revisions) == 0 {
		c.Revisions = nil
	}
	if len(c.Runs) == 0 {
		c.Runs = nil
	}
	if len(c.Disclosed) == 0 {
		c.Disclosed = nil
	}
	if len(c.LastReject) == 0 {
		c.LastReject = nil
	}
	return c
}

// canonicalBundle returns b normalized, with every empty slice nil.
func canonicalBundle(b holdout.Bundle) holdout.Bundle {
	n := normalizedBundle(b)
	if len(n.Scenarios) == 0 {
		n.Scenarios = nil
	}
	for i := range n.Scenarios {
		if len(n.Scenarios[i].Private) == 0 {
			n.Scenarios[i].Private = nil
		}
	}
	if len(n.Files) == 0 {
		n.Files = nil
	}
	return n
}

// canonicalFiles returns files, or nil if it is empty.
func canonicalFiles(files []holdout.FileMeta) []holdout.FileMeta {
	if len(files) == 0 {
		return nil
	}
	return files
}
