// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package cost is the meter: it turns what a launched session or a CI job consumed into run records (COST-5), and
// answers what a feature, a team or a train has cost. Its notifications are in internal/cost/notify.
//
// Nothing in production calls it yet. The scheduler owner calls [Meter.RecordSession] at session end, and the CI
// owner calls [Meter.RecordCIJobs] (see docs/design/cost.md).
package cost

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/quota"
	"github.com/elliott-davis/lightsout/internal/runrecord"
)

// InstallSource supplies the current install config, read fresh at each call so a team change in the install file
// takes effect on the next record.
type InstallSource interface {
	Current(ctx context.Context) (*install.Config, error)
}

// Config configures a [Meter]. Every field is required.
type Config struct {
	Ledger  runrecord.Ledger
	Install InstallSource
	Clock   func() time.Time
	Logger  *slog.Logger
}

// Meter records and totals cost. It holds no per-feature state and is safe for concurrent use.
type Meter struct{ cfg Config }

// New validates the configuration.
func New(cfg Config) (*Meter, error) {
	switch {
	case cfg.Ledger == nil:
		return nil, errors.New("cost: nil ledger")
	case cfg.Install == nil:
		return nil, errors.New("cost: nil install source")
	case cfg.Clock == nil:
		return nil, errors.New("cost: nil clock")
	case cfg.Logger == nil:
		return nil, errors.New("cost: nil logger")
	}
	return &Meter{cfg: cfg}, nil
}

// Attribution says what a record is charged to. It comes from the factory's own launch, bind and plan state, never
// from a usage report (SEC-1): a report is untrusted input, and the numbers in it are only trusted when they come
// from the meter outside the sandbox.
type Attribution struct {
	Repo forge.RepoID
	// Feature is the node ID of the feature's issue. Change is the factory change in it. Either may be empty for a
	// train-wide record, but a record needs a Feature or a Train.
	Feature      string
	Change       string
	PlanRevision string
	Train        string
	// Role is the agent role of a session, or empty.
	Role string
}

// SessionEnd is what a session consumed, reported once at its end.
type SessionEnd struct {
	// RequestID is the session's request ID (^[A-Za-z0-9._:-]{1,128}$): the idempotency key of the record.
	RequestID string
	// Outcome comes from the runtime's stop reason.
	Outcome runrecord.Outcome
	// Tokens and GPUSeconds are the trusted meter's whole-session totals (the WI-30 gateway, outside the sandbox).
	Tokens, GPUSeconds int64
}

// Recorded is the outcome of a recording call.
type Recorded struct {
	// New is how many records were stored, Repeats how many were replays of a stored record, Skipped how many CI jobs
	// carried no cost (not ours, incomplete or skipped) and Anomalous how many were refused for an impossible duration.
	New, Repeats, Skipped, Anomalous int
	// Charges are the distinct (team, UTC month) pairs of the records the call stored or replayed, sorted. Each is
	// taken from the stored record, so the first write wins: its team is the one charged then and its month the month
	// of its At. A replay whose kept attribution is another feature adds no charge, so a caller never learns the team
	// of a feature it did not charge. A session gives one charge, a CI batch every team and month touched. With no
	// record it is empty.
	Charges []Charge
}

// Charge is a team and the UTC month ("2006-01") a record was charged in.
type Charge struct {
	Team, Period string
}

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// chargeTeam is who pays for repo under the current install file.
func (m *Meter) chargeTeam(ctx context.Context, repo forge.RepoID) (string, error) {
	cfg, err := m.cfg.Install.Current(ctx)
	if err != nil {
		return "", fmt.Errorf("read install config: %w", err)
	}
	if cfg == nil {
		return "", errors.New("read install config: nil config")
	}
	return string(quota.ChargeFor(cfg.Quotas(), repo).Team), nil
}

func (m *Meter) now() time.Time { return m.cfg.Clock().UTC().Truncate(time.Microsecond) }

// RecordSession records one launched session, written once at its end. A repeat of the same RequestID with the same
// outcome and usage is counted once; the same RequestID with other usage or outcome is [runrecord.ErrConflict].
func (m *Meter) RecordSession(ctx context.Context, a Attribution, end SessionEnd) (Recorded, error) {
	if !requestIDPattern.MatchString(end.RequestID) {
		return Recorded{}, fmt.Errorf("%w: request ID does not match %s", runrecord.ErrInvalid, requestIDPattern)
	}
	team, err := m.chargeTeam(ctx, a.Repo)
	if err != nil {
		return Recorded{}, err
	}
	rec := runrecord.Record{
		ID: SessionRecordID(end.RequestID), Source: runrecord.SourceSession, SourceRef: "session:" + end.RequestID,
		Repo: string(a.Repo), Feature: a.Feature, Change: a.Change, PlanRevision: a.PlanRevision, Train: a.Train,
		Team: team, Role: a.Role, Outcome: end.Outcome, At: m.now(),
		Usage: runrecord.Usage{Tokens: end.Tokens, GPUSeconds: end.GPUSeconds},
	}
	out := Recorded{}
	if err := m.store(ctx, rec, &out); err != nil {
		return out, err
	}
	return out, nil
}

// store appends rec and counts it in out.
func (m *Meter) store(ctx context.Context, rec runrecord.Record, out *Recorded) error {
	got, isNew, err := m.cfg.Ledger.Append(ctx, rec)
	if err != nil {
		return fmt.Errorf("append run record: %w", err)
	}
	if got.Feature == rec.Feature {
		c := Charge{Team: got.Team, Period: got.At.UTC().Format("2006-01")}
		if !slices.Contains(out.Charges, c) {
			out.Charges = append(out.Charges, c)
			slices.SortFunc(out.Charges, func(a, b Charge) int {
				return cmp.Or(cmp.Compare(a.Team, b.Team), cmp.Compare(a.Period, b.Period))
			})
		}
	}
	if isNew {
		out.New++
		return nil
	}
	out.Repeats++
	if got.Feature != rec.Feature || got.Change != rec.Change || got.PlanRevision != rec.PlanRevision ||
		got.Train != rec.Train || got.Team != rec.Team || got.Role != rec.Role {
		m.cfg.Logger.DebugContext(ctx, "cost_attribution_kept")
	}
	return nil
}

// maxCIJobSeconds is the longest CI job a record can hold.
const maxCIJobSeconds = runrecord.MaxCISeconds

// RecordCIJobs records finished CI job executions, every attempt included (COST-5). A job is skipped, and never
// hashed, if it is not in a.Repo, has no run or job ID, has no conclusion, has a zero time or ends before it starts.
// A skipped conclusion carries no cost and is counted as skipped. Success and neutral are succeeded, failure,
// cancelled and timed-out are failed, and any other conclusion is skipped. A duration over 35 days is refused as
// anomalous. Errors are joined, and the other jobs are still recorded.
func (m *Meter) RecordCIJobs(ctx context.Context, a Attribution, jobs []forge.JobExecution) (Recorded, error) {
	team, err := m.chargeTeam(ctx, a.Repo)
	if err != nil {
		return Recorded{}, err
	}
	out := Recorded{}
	var errs []error
	for i := range jobs {
		j := &jobs[i]
		if j.Repo != a.Repo || j.RunID == "" || j.JobID == "" || j.Conclusion == forge.ConclusionNone ||
			j.Started.IsZero() || j.Completed.IsZero() || j.Completed.Before(j.Started) {
			out.Skipped++
			continue
		}
		var outcome runrecord.Outcome
		switch j.Conclusion {
		case forge.ConclusionSuccess, forge.ConclusionNeutral:
			outcome = runrecord.OutcomeSucceeded
		case forge.ConclusionFailure, forge.ConclusionCancelled, forge.ConclusionTimedOut:
			outcome = runrecord.OutcomeFailed
		case forge.ConclusionNone, forge.ConclusionSkipped:
			out.Skipped++
			continue
		default: // a value this version does not know
			out.Skipped++
			continue
		}
		d := j.Completed.Sub(j.Started)
		if d > time.Duration(maxCIJobSeconds)*time.Second {
			out.Anomalous++
			m.cfg.Logger.WarnContext(ctx, "cost_ci_job_anomalous")
			continue
		}
		rec := runrecord.Record{
			ID: CIJobRecordID(a.Repo, j.RunID, j.JobID), Source: runrecord.SourceCIJob,
			SourceRef: "ci:" + j.RunID + "/" + j.RunAttempt + "/" + j.JobID,
			Repo:      string(a.Repo), Feature: a.Feature, Change: a.Change, PlanRevision: a.PlanRevision, Train: a.Train,
			Team: team, Role: a.Role, Outcome: outcome, At: m.now(),
			Usage: runrecord.Usage{CISeconds: int64((d + time.Second - 1) / time.Second)},
		}
		if err := m.store(ctx, rec, &out); err != nil {
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}

// SessionRecordID is the record ID of a session: a digest of the request ID.
func SessionRecordID(requestID string) string {
	return recordID("lightsout.cost.session.v1", requestID)
}

// CIJobRecordID is the record ID of a CI job execution: a digest of the repo, run and job. Each attempt of a job has
// its own job ID, so each attempt is its own record.
func CIJobRecordID(repo forge.RepoID, runID, jobID string) string {
	return recordID("lightsout.cost.ci-job.v1", string(repo), runID, jobID)
}

// recordID is the SHA-256 over uvarint-length-prefixed fields, as 64 hex digits, so no two field lists share a digest.
func recordID(fields ...string) string {
	var n [binary.MaxVarintLen64]byte
	h := sha256.New()
	for _, f := range fields {
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(f)))])
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}
